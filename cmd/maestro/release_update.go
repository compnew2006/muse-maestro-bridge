package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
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
	if err := checkPublishedManifest(c, *manifestURL, *version, *fingerprint); err != nil {
		return err
	}
	relay := *relayURL
	if relay == "" {
		relay = *mailboxURL
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	outcomes, err := svc.BroadcastReleaseUpdate(c.ctx, maestro.ReleaseUpdateParams{
		Version: *version, Source: *source, ManifestURL: *manifestURL,
		UpdateFingerprint: *fingerprint, RelayURL: relay,
		RespondWithin: *respondWithin,
	})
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
// it names this version, carries the fingerprint members pin,
// is unexpired, and covers the skill and the client binary. A
// release published without its manifest (v1.23.0) therefore
// cannot be broadcast until the manifest is signed and
// published — members are never asked to install unsigned.
func checkPublishedManifest(c *cliEnv, manifestURL, version, fingerprint string) error {
	if manifestURL == "" {
		return fmt.Errorf("maestro: --manifest-url is required: sign the manifest with maestro update-sign, publish it at the official source, then broadcast")
	}
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return fmt.Errorf("maestro: manifest url: %w", err)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("maestro: fetch published manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("maestro: published manifest %s answered %s; publish the signed manifest before broadcasting", manifestURL, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("maestro: read published manifest: %w", err)
	}
	manifest, err := update.DecodeManifest(raw)
	if err != nil {
		return fmt.Errorf("maestro: published manifest does not decode: %w", err)
	}
	if manifest.Version != version {
		return fmt.Errorf("maestro: published manifest is for %s, not %s", manifest.Version, version)
	}
	normalize := func(fp string) string {
		return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(fp))
	}
	if normalize(manifest.SignerFingerprint) != normalize(fingerprint) {
		return fmt.Errorf("maestro: published manifest signer does not match --update-fingerprint")
	}
	if !time.Now().UTC().Before(manifest.ExpiresAt) {
		return fmt.Errorf("maestro: published manifest expired at %s; sign and publish a fresh one", manifest.ExpiresAt.Format(time.RFC3339))
	}
	if len(manifest.Signature) == 0 {
		return fmt.Errorf("maestro: published manifest carries no signature")
	}
	names := map[string]bool{}
	for _, artifact := range manifest.Artifacts {
		names[artifact.Name] = true
	}
	if !names["SKILL.md"] || !names["client-linux-amd64"] {
		return fmt.Errorf("maestro: published manifest must cover SKILL.md and client-linux-amd64 (has %v)", names)
	}
	return nil
}
