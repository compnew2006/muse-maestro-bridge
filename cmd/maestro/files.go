package main

import (
	"fmt"
	"time"

	"muse-maestro-bridge/internal/maestro"
	"muse-maestro-bridge/internal/store"
)

// Artifact commands (Task 10): the maestro is the canonical home.
// file-list/file-show read the registry; file-accept moves the
// canonical pointer (accepting a conflict is the explicit
// resolution); file-reject closes a version; file-send distributes
// a version (default canonical) to a member.

func printArtifact(c *cliEnv, art store.Artifact) {
	fmt.Fprintf(c.stdout, "%s %q canonical=v%d created_by=%s\n",
		art.ArtifactID, art.Name, art.CanonicalVersion, art.CreatedBy)
	for _, v := range art.Versions {
		fmt.Fprintf(c.stdout, "  v%d base=v%d %s %s size=%d sha256=%s by=%s",
			v.Version, v.BaseVersion, v.Mode, v.State, v.Size, v.SHA256, v.SubmittedBy)
		if v.Conflict {
			fmt.Fprint(c.stdout, " conflict")
		}
		if v.Reference != "" {
			fmt.Fprintf(c.stdout, " reference=%s", v.Reference)
		}
		if v.DecidedBy != "" {
			fmt.Fprintf(c.stdout, " decided_by=%s reason=%q", v.DecidedBy, v.DecisionReason)
		}
		fmt.Fprintln(c.stdout)
	}
}

func (c *cliEnv) cmdFileList(args []string) error {
	fs := c.flags("file-list")
	dbPath := c.dbFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	artifacts, err := st.ListArtifacts()
	if err != nil {
		return err
	}
	if len(artifacts) == 0 {
		fmt.Fprintln(c.stdout, "no artifacts")
		return nil
	}
	for _, art := range artifacts {
		printArtifact(c, art)
	}
	return nil
}

func (c *cliEnv) cmdFileShow(args []string) error {
	fs := c.flags("file-show")
	dbPath := c.dbFlag(fs)
	artifact := fs.String("artifact", "", "artifact id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *artifact == "" {
		return fmt.Errorf("--artifact is required")
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	art, found, err := st.GetArtifact(*artifact)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("unknown artifact %q", *artifact)
	}
	printArtifact(c, art)
	return nil
}

func (c *cliEnv) cmdFileDecide(accept bool) func([]string) error {
	return func(args []string) error {
		name := "file-reject"
		if accept {
			name = "file-accept"
		}
		fs := c.flags(name)
		dbPath := c.dbFlag(fs)
		artifact := fs.String("artifact", "", "artifact id")
		version := fs.Int("version", 0, "version to decide")
		actor := fs.String("actor", "maestro", "decider: maestro|owner")
		reason := fs.String("reason", "", "decision reason (recorded)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *artifact == "" || *version <= 0 || *reason == "" {
			return fmt.Errorf("--artifact, --version and --reason are required")
		}
		if *actor != "maestro" && *actor != "owner" {
			return fmt.Errorf("--actor must be maestro or owner")
		}
		st, err := c.openStore(*dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		if accept {
			err = st.AcceptArtifactVersion(*artifact, *version, *actor, *reason, time.Now())
		} else {
			err = st.RejectArtifactVersion(*artifact, *version, *actor, *reason, time.Now())
		}
		if err != nil {
			return err
		}
		art, _, err := st.GetArtifact(*artifact)
		if err != nil {
			return err
		}
		printArtifact(c, art)
		return nil
	}
}

func (c *cliEnv) cmdFileSend(args []string) error {
	fs := c.flags("file-send")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	to := fs.String("to", "", "recipient member")
	artifact := fs.String("artifact", "", "artifact id")
	version := fs.Int("version", 0, "version to send (0 = canonical)")
	nonce := fs.String("idempotency-key", "", "distribution idempotency nonce (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *to == "" || *artifact == "" || *nonce == "" {
		return fmt.Errorf("--to, --artifact and --idempotency-key are required")
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	if err := svc.SendArtifact(c.ctx, *to, *artifact, *version, *nonce); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "artifact %s v%d queued for %s\n", *artifact, *version, *to)
	return nil
}
