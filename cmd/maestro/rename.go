package main

import (
	"encoding/json"
	"fmt"
	"time"

	"wakilmesh/internal/store"
)

// cmdRename is the member-rename surface (ADR-0011), on the same
// owner-approval pattern as role/invite: without --approval it
// records the request; with an approved approval it executes
// exactly that from->to once. Execution prints both fingerprints
// (the hash covers the name, so it changes; keys, roles, and
// confirmation carry across) and the live steps that remain:
// mailbox D1 rename, then the member's client rename + announce.
func (c *cliEnv) cmdRename(args []string) error {
	fs := c.flags("rename")
	dbPath := c.dbFlag(fs)
	member := fs.String("member", "", "current member name")
	to := fs.String("to", "", "new member name")
	reason := fs.String("reason", "", "reason (required, audited)")
	approval := fs.String("approval", "", "approved approval id to execute (see owner-approvals)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now().UTC()
	if *approval == "" {
		if *member == "" || *to == "" {
			return fmt.Errorf("--member and --to are required")
		}
		req, err := st.RequestMemberRename(*member, *to, "maestro", *reason, now)
		if err != nil {
			return err
		}
		alertApprovalRequest(st, req)
		fmt.Fprintf(c.stdout, "rename %s -> %s waits for owner approval %s; after owner-approve, run rename --approval %s\n",
			*member, *to, req.ID, req.ID)
		printApproval(c, req)
		return nil
	}
	if *member != "" || *to != "" {
		// --approval executes exactly the approved from->to; a
		// --member/--to that disagrees is an operator error,
		// never a silent override.
		req, found, err := st.GetApproval(*approval)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("approval %s not found", *approval)
		}
		var key struct {
			From string `json:"from"`
			To   string `json:"to"`
		}
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil {
			return err
		}
		if (*member != "" && *member != key.From) || (*to != "" && *to != key.To) {
			return fmt.Errorf(
				"--member/--to (%s -> %s) do not match approval %s (%s -> %s); refusing",
				*member, *to, *approval, key.From, key.To)
		}
	}
	result, err := st.ExecuteMemberRename(*approval, "maestro", now)
	if err != nil {
		return err
	}
	_, _ = st.ClearAlerts("owner_approval_needed:"+*approval, result.OldName, now)
	fmt.Fprintf(c.stdout, "renamed %s -> %s role=%s confirmed=%v\nold fingerprint: %s\nnew fingerprint: %s\n",
		result.OldName, result.Member.Name, result.Member.CurrentRole,
		result.Member.Confirmed, result.OldFingerprint, result.NewFingerprint)
	if result.RevokedInvites > 0 {
		fmt.Fprintf(c.stdout, "revoked %d live invite(s) bound to %s or %s\n",
			result.RevokedInvites, result.OldName, result.Member.Name)
	}
	if result.SupersededApprovals > 0 {
		fmt.Fprintf(c.stdout, "superseded %d pending approval(s) naming %s or %s; re-request under %s\n",
			result.SupersededApprovals, result.OldName, result.Member.Name, result.Member.Name)
	}
	fmt.Fprintf(c.stdout,
		"%s stays reserved and routes to %s until rename-release. Next live steps: rename the mailbox row in D1 (mailbox/README.md), then the member runs: client rename --from %s --to %s\n",
		result.OldName, result.Member.Name, result.OldName, result.Member.Name)
	return nil
}

// cmdRenameRelease frees a reserved renamed-away name for a fresh
// join, under its own recorded owner approval (ADR-0011). It is
// deliberately separate from the rename: until it executes, the
// old name routes to the renamed member and cannot be claimed.
func (c *cliEnv) cmdRenameRelease(args []string) error {
	fs := c.flags("rename-release")
	dbPath := c.dbFlag(fs)
	member := fs.String("member", "", "reserved old name to release")
	reason := fs.String("reason", "", "reason (required, audited)")
	approval := fs.String("approval", "", "approved approval id to execute (see owner-approvals)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now().UTC()
	if *approval == "" {
		if *member == "" {
			return fmt.Errorf("--member is required")
		}
		unacked, err := st.UnackedOldNameMail(*member)
		if err != nil {
			return err
		}
		if unacked > 0 {
			fmt.Fprintf(c.stdout,
				"WARNING: %d unacked queue envelope(s) still carry %s; drain them (member polls/acks under the new name) before executing — execution does not accept until they are acked, and after a fresh join late mail under %s belongs to the new holder\n",
				unacked, *member, *member)
		}
		req, err := st.RequestMemberNameRelease(*member, "maestro", *reason, now)
		if err != nil {
			return err
		}
		alertApprovalRequest(st, req)
		fmt.Fprintf(c.stdout, "release of %s waits for owner approval %s; after owner-approve, run rename-release --approval %s\n",
			*member, req.ID, req.ID)
		printApproval(c, req)
		return nil
	}
	if *member != "" {
		req, found, err := st.GetApproval(*approval)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("approval %s not found", *approval)
		}
		var key struct {
			OldName string `json:"old_name"`
		}
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil {
			return err
		}
		if *member != key.OldName {
			return fmt.Errorf(
				"--member %s does not match approval %s (release of %s); refusing",
				*member, *approval, key.OldName)
		}
	}
	alias, err := st.ExecuteMemberNameRelease(*approval, "maestro", now)
	if err != nil {
		return err
	}
	_, _ = st.ClearAlerts("owner_approval_needed:"+*approval, alias.OldName, now)
	fmt.Fprintf(c.stdout, "released %s (was renamed to %s); no unacked queue mail carried it, and it may now be invited and joined fresh.\n",
		alias.OldName, alias.NewName)
	return nil
}

// printAliases lists rename aliases after the roster (members
// command), so a reserved old name is never invisible state.
func printAliases(c *cliEnv, st *store.Store) {
	aliases, err := st.ListAliases()
	if err != nil {
		return
	}
	for _, a := range aliases {
		fmt.Fprintf(c.stdout, "alias %s -> %s state=%s renamed_at=%s\n",
			a.OldName, a.NewName, a.State, a.RenamedAt.Format(time.RFC3339))
	}
}
