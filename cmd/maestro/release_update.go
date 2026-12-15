package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"wakilmesh/internal/maestro"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/update"
)

// Release update broadcast CLI (ADR-0017, owner order
// 2026-12-15): after deploying its own new binary, the maestro
// sends the update task to every present member itself and
// follows their announcements; the owner is brought in only by
// the release_update_overdue alert when a member does not
// respond by the deadline.

func (c *cliEnv) cmdUpdateBroadcast(args []string) error {
	fs := c.flags("update-broadcast")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	version := fs.String("version", protocol.CurrentSkillVersion,
		"release skill version (must equal this maestro's; deploy the maestro first)")
	source := fs.String("source", "",
		"official release source: https URL or repo:<owner>/<repo>@<rev>:<path> (required, no credentials)")
	updateKey := c.updateKeyFlag(fs)
	manifestURL := fs.String("manifest-url", "",
		"published signed manifest https address (required; sign with maestro update-sign and publish at the official source first)")
	fingerprint := fs.String("update-fingerprint", "",
		"update-key fingerprint from `maestro update-public` (required, public material)")
	relayURL := fs.String("relay-url", "",
		"team relay https address repeated in the brief (default: --mailbox-url)")
	respondWithin := fs.Duration("respond-within", maestro.DefaultReleaseUpdateRespondWithin,
		"deadline for a present member to accept before the owner is alerted")
	if err := fs.Parse(args); err != nil {
		return err
	}
	relay := *relayURL
	if relay == "" {
		relay = *mailboxURL
	}
	params := maestro.ReleaseUpdateParams{
		Version: *version, Source: *source, ManifestURL: *manifestURL,
		UpdateFingerprint: *fingerprint, RelayURL: relay,
		RespondWithin: *respondWithin,
	}
	if err := params.Validate(); err != nil {
		return err
	}
	if err := checkPublishedManifest(c, *manifestURL, *version, *fingerprint, *updateKey, *respondWithin); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	outcomes, err := svc.BroadcastReleaseUpdate(c.ctx, params)
	for _, outcome := range outcomes {
		deadline := "-"
		if outcome.Deadline != nil {
			deadline = outcome.Deadline.Format(time.RFC3339)
		}
		fmt.Fprintf(c.stdout, "%s announced=%s presence=%s action=%s task=%s deadline=%s\n",
			outcome.Member, outcome.Announced, outcome.Presence,
			outcome.Action, outcome.TaskID, deadline)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stderr, "follow announcements with `maestro update-status`; a member who does not accept by the deadline raises release_update_overdue for the owner")
	return nil
}

func (c *cliEnv) cmdUpdateStatus(args []string) error {
	fs := c.flags("update-status")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	version := fs.String("version", protocol.CurrentSkillVersion,
		"release skill version to follow")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	rows, err := svc.ReleaseUpdateStatus(*version)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Fprintln(c.stdout, "no members")
		return nil
	}
	for _, row := range rows {
		state := row.TaskState
		if state == "" {
			state = "not_sent"
		}
		deadline := "-"
		if row.Deadline != nil {
			deadline = row.Deadline.Format(time.RFC3339)
		}
		fmt.Fprintf(c.stdout, "%s announced=%s presence=%s task=%s state=%s deadline=%s done=%t overdue=%t\n",
			row.Member, row.Announced, row.Presence, row.TaskID,
			state, deadline, row.Done, row.Overdue)
	}
	return nil
}

// checkPublishedManifest fetches the signed manifest from its
// published address before any update task goes out and checks
// it the way a member will: inputs validated before any fetch,
// Ed25519 signature against the update key, this version, kind
// skill, no rollback, exact artifact set, and expiry beyond the
// accept window. A release published without its manifest
// (v1.23.0) therefore cannot be broadcast until the manifest is
// signed and published — members are never asked to install
// unsigned, and a forged manifest never gets broadcast either.
func checkPublishedManifest(c *cliEnv, manifestURL, version, fingerprint, updateKeyPath string, respondWithin time.Duration) error {
	if version != protocol.CurrentSkillVersion {
		return fmt.Errorf("maestro: release %s is not what this maestro runs (%s); deploy the maestro binary first, then broadcast", version, protocol.CurrentSkillVersion)
	}
	u, err := url.Parse(manifestURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("maestro: --manifest-url must be the published signed manifest https address without credentials, query, or fragment; sign it with maestro update-sign and publish it at the official source before broadcasting")
	}
	if !maestro.PublicHost(u.Hostname()) {
		return fmt.Errorf("maestro: --manifest-url host %q is not reachable by members", u.Hostname())
	}
	key, err := loadUpdateKey(updateKeyPath)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return fmt.Errorf("maestro: manifest url: %w", err)
	}
	transport := newManifestTransport(http.ProxyFromEnvironment)
	client := &http.Client{
		Timeout:       30 * time.Second,
		Transport:     transport,
		CheckRedirect: checkManifestRedirect,
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("maestro: fetch published manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("maestro: published manifest %s answered %s; publish the signed manifest before broadcasting", manifestURL, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil {
		return fmt.Errorf("maestro: read published manifest: %w", err)
	}
	if len(raw) > 1<<20 {
		return fmt.Errorf("maestro: published manifest exceeds 1MiB")
	}
	manifest, err := update.DecodeManifest(raw)
	if err != nil {
		return fmt.Errorf("maestro: published manifest does not decode: %w", err)
	}
	if manifest.Version != version {
		return fmt.Errorf("maestro: published manifest is for %s, not %s", manifest.Version, version)
	}
	if manifest.Kind != "skill" || manifest.Rollback {
		return fmt.Errorf("maestro: published manifest kind=%q rollback=%v; a release broadcast carries a forward skill manifest", manifest.Kind, manifest.Rollback)
	}
	if err := update.VerifyManifest(key.Public(), fingerprint, manifest, time.Now().UTC()); err != nil {
		return fmt.Errorf("maestro: published manifest fails verification: %w", err)
	}
	if !manifest.ExpiresAt.After(time.Now().UTC().Add(respondWithin)) {
		return fmt.Errorf("maestro: published manifest expires %s, inside the accept window; sign and publish a fresh one", manifest.ExpiresAt.Format(time.RFC3339))
	}
	names := map[string]bool{}
	for _, artifact := range manifest.Artifacts {
		names[artifact.Name] = true
	}
	if len(names) != 2 || !names["SKILL.md"] || !names["client-linux-amd64"] {
		return fmt.Errorf("maestro: published manifest must cover exactly SKILL.md and client-linux-amd64")
	}
	return nil
}

// checkManifestRedirect holds every redirect hop to public
// https without credentials. A query is allowed: release-asset
// hosts (GitHub) redirect to a signed download address carrying
// one, and the manifest signature check is what vouches for the
// bytes either way.
func checkManifestRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("too many redirects")
	}
	if req.URL.Scheme != "https" || req.URL.User != nil ||
		req.URL.Fragment != "" ||
		!maestro.PublicHost(req.URL.Hostname()) {
		return fmt.Errorf("redirect to %s refused: public https without credentials only", req.URL.Redacted())
	}
	return nil
}

// manifestTransport picks the fetch path per request, redirects
// included: behind a configured egress proxy the proxy makes the
// public connection, so the public-address dial guard cannot
// apply to the proxy hop; a request the proxy rules send direct
// (NO_PROXY) keeps the resolved-address guard. The target and
// every redirect stay held to public https by the checks in
// checkPublishedManifest either way.
type manifestTransport struct {
	proxy   func(*http.Request) (*url.URL, error)
	proxied http.RoundTripper
	direct  http.RoundTripper
}

func newManifestTransport(proxy func(*http.Request) (*url.URL, error)) *manifestTransport {
	return &manifestTransport{
		proxy:   proxy,
		proxied: &http.Transport{Proxy: proxy},
		direct:  &http.Transport{DialContext: publicDialContext},
	}
}

func (t *manifestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxyURL, err := t.proxy(req)
	if err != nil {
		return nil, err
	}
	if proxyURL != nil {
		return t.proxied.RoundTrip(req)
	}
	return t.direct.RoundTrip(req)
}

// publicDialContext resolves the host and dials only a public
// address, so a name resolving into private space cannot be
// fetched even when the literal host looked public.
func publicDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var lastErr error
	for _, ip := range ips {
		if !maestro.PublicHost(ip.IP.String()) {
			lastErr = fmt.Errorf("host %q resolves to non-public address %s", host, ip.IP)
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("host %q resolved to no addresses", host)
	}
	return nil, lastErr
}
