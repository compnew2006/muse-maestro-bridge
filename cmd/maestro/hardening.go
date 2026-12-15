package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wakilmesh/internal/update"
)

// Task 13 CLI: invite revocation, operating limits, and the
// separate update-signing key. The update private key is a 0600
// file outside the repo (env MAESTRO_UPDATE_KEY or --update-key);
// it is never the maestro identity key and never travels.

func (c *cliEnv) updateKeyFlag(fs interface {
	String(string, string, string) *string
}) *string {
	return fs.String("update-key", c.getenv("MAESTRO_UPDATE_KEY"), "update signing key file (0600, outside repo)")
}

func loadUpdateKey(path string) (*update.Key, error) {
	if path == "" {
		return nil, fmt.Errorf("--update-key or MAESTRO_UPDATE_KEY is required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("update key file %s is group/world accessible (%v); chmod 600 it", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return update.ImportPrivate(raw)
}

func (c *cliEnv) cmdInviteRevoke(args []string) error {
	fs := c.flags("invite-revoke")
	dbPath := c.dbFlag(fs)
	member := fs.String("member", "", "member whose live invite to revoke")
	reason := fs.String("reason", "", "reason (required, reported to owner)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *member == "" || strings.TrimSpace(*reason) == "" {
		return fmt.Errorf("--member and --reason are required")
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	revoked, err := st.RevokeInvite(*member, "owner", *reason, time.Now().UTC())
	if err != nil {
		return err
	}
	if !revoked {
		fmt.Fprintf(c.stdout, "no live invite for %s (nothing revoked; reason: %s)\n", *member, *reason)
		return nil
	}
	fmt.Fprintf(c.stdout, "invite for %s revoked (reason: %s); a fresh invite needs owner approval as usual\n", *member, *reason)
	return nil
}

func (c *cliEnv) cmdLimits(args []string) error {
	fs := c.flags("limits")
	dbPath := c.dbFlag(fs)
	set := fs.Bool("set", false, "persist the limits below (owner decision, audited)")
	// Partial --set: only flags actually given change; the rest
	// keep their stored values (defaults only until first set),
	// never reset to defaults behind the owner's back.
	maxMembers := fs.Int("max-members", 0, "non-maestro member cap (unset keeps stored value)")
	maxTasks := fs.Int("max-active-tasks", 0, "active task cap (unset keeps stored value)")
	maxProjects := fs.Int("max-active-projects", 0, "active project cap (unset keeps stored value)")
	maxQueued := fs.Int("max-queued-per-member", 0, "unacked queue cap per member (unset keeps stored value)")
	maxInvites := fs.Int("max-invites-per-hour", 0, "invite issuance cap per hour (unset keeps stored value)")
	maxJoinFailures := fs.Int("max-join-failures-per-hour", 0, "rejected joins per hour before rate-limit (unset keeps stored value)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if *set {
		limits, err := st.OperatingLimits()
		if err != nil {
			return err
		}
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "max-members":
				limits.MaxMembers = *maxMembers
			case "max-active-tasks":
				limits.MaxActiveTasks = *maxTasks
			case "max-active-projects":
				limits.MaxActiveProjects = *maxProjects
			case "max-queued-per-member":
				limits.MaxQueuedPerMember = *maxQueued
			case "max-invites-per-hour":
				limits.MaxInvitesPerHour = *maxInvites
			case "max-join-failures-per-hour":
				limits.MaxJoinFailuresPerHour = *maxJoinFailures
			}
		})
		if err := st.SetOperatingLimits(limits, "owner", time.Now().UTC()); err != nil {
			return err
		}
		fmt.Fprintln(c.stdout, "operating limits updated (audited; enforced in store transactions)")
	}
	limits, err := st.OperatingLimits()
	if err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(limits, "", "  ")
	fmt.Fprintln(c.stdout, string(raw))
	return nil
}

func (c *cliEnv) cmdUpdateKeygen(args []string) error {
	fs := c.flags("update-keygen")
	keyPath := c.updateKeyFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyPath == "" {
		return fmt.Errorf("--update-key or MAESTRO_UPDATE_KEY is required")
	}
	if _, err := os.Stat(*keyPath); err == nil {
		return fmt.Errorf("update key file %s already exists; keeping the existing file instead of overwriting (rotation needs a fresh owner install prompt)", *keyPath)
	}
	key, err := update.GenerateKey()
	if err != nil {
		return err
	}
	raw, err := key.ExportPrivate()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*keyPath), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(*keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	pub, _ := json.MarshalIndent(key.Public(), "", "  ")
	fmt.Fprintf(c.stdout, "update key written to %s (0600, keep outside the repo; separate from the maestro identity)\npublic key:\n%s\nfingerprint: %s\npin this fingerprint in both install prompts\n",
		*keyPath, pub, key.Public().Fingerprint())
	return nil
}

func (c *cliEnv) cmdUpdatePublic(args []string) error {
	fs := c.flags("update-public")
	keyPath := c.updateKeyFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	key, err := loadUpdateKey(*keyPath)
	if err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(key.Public(), "", "  ")
	fmt.Fprintln(c.stdout, string(raw))
	fmt.Fprintf(c.stderr, "fingerprint: %s\npin this fingerprint in both install prompts\n", key.Public().Fingerprint())
	return nil
}

// readArtifactFiles reads name=path pairs into memory.
func readArtifactFiles(pairs []string) (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, pair := range pairs {
		name, path, ok := strings.Cut(pair, "=")
		if !ok || name == "" || path == "" {
			return nil, fmt.Errorf("artifact %q: want name=path", pair)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		files[name] = raw
	}
	return files, nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func (c *cliEnv) cmdUpdateSign(args []string) error {
	fs := c.flags("update-sign")
	keyPath := c.updateKeyFlag(fs)
	kind := fs.String("kind", "skill", "skill|client|maestro")
	version := fs.String("version", "", "update version, e.g. wakilmesh/1.11.0")
	rollback := fs.Bool("rollback", false, "signed owner-announced rollback (only downgrade path)")
	expires := fs.Duration("expires", 7*24*time.Hour, "manifest validity window")
	out := fs.String("out", "", "manifest output file (default stdout)")
	var artifacts stringList
	fs.Var(&artifacts, "artifact", "name=path (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *version == "" || len(artifacts) == 0 {
		return fmt.Errorf("--version and at least one --artifact name=path are required")
	}
	key, err := loadUpdateKey(*keyPath)
	if err != nil {
		return err
	}
	files, err := readArtifactFiles(artifacts)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	manifest, err := update.NewManifest(*kind, *version, files, now, now.Add(*expires), *rollback)
	if err != nil {
		return err
	}
	manifest, err = update.Sign(key, manifest)
	if err != nil {
		return err
	}
	raw, err := update.EncodeManifest(manifest)
	if err != nil {
		return err
	}
	if *out == "" {
		fmt.Fprintln(c.stdout, string(raw))
	} else {
		if err := os.WriteFile(*out, append(raw, '\n'), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "signed %s update %s (%d artifacts, rollback=%v) -> %s\nannounce this update to the owner before members install it\n",
			*kind, *version, len(artifacts), *rollback, *out)
	}
	return nil
}

func (c *cliEnv) cmdUpdateVerify(args []string) error {
	fs := c.flags("update-verify")
	pubFile := fs.String("update-public-file", "", "update public key JSON from the install prompt")
	fingerprint := fs.String("update-fingerprint", "", "pinned update fingerprint")
	manifestFile := fs.String("manifest", "", "signed manifest JSON")
	current := fs.String("current", "", "currently installed version (downgrade check)")
	var artifacts stringList
	fs.Var(&artifacts, "artifact", "name=path (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pubFile == "" || *fingerprint == "" || *manifestFile == "" || len(artifacts) == 0 {
		return fmt.Errorf("--update-public-file, --update-fingerprint, --manifest and --artifact are required")
	}
	rawPub, err := os.ReadFile(*pubFile)
	if err != nil {
		return err
	}
	var pub update.Public
	if err := json.Unmarshal(rawPub, &pub); err != nil {
		return fmt.Errorf("parse update public key: %w", err)
	}
	rawManifest, err := os.ReadFile(*manifestFile)
	if err != nil {
		return err
	}
	manifest, err := update.DecodeManifest(rawManifest)
	if err != nil {
		return err
	}
	files, err := readArtifactFiles(artifacts)
	if err != nil {
		return err
	}
	if err := update.Verify(pub, *fingerprint, manifest, *current, files, time.Now().UTC()); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "update verified: %s %s signed by pinned key %s (rollback=%v); announce to the owner, then install\n",
		manifest.Kind, manifest.Version, *fingerprint, manifest.Rollback)
	return nil
}
