package client

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	"wakilmesh/internal/protocol"
)

// Member rename, client side (ADR-0011). The maestro renames
// first (owner-approved, old name reserved and routing to the
// new), the mailbox row follows in D1, then this runs: the local
// identity is re-expressed under the new name with the same keys
// and role, the database member moves, and the previous name is
// remembered so mail sealed to it still opens. The mailbox token
// file is untouched — the token hash in D1 now resolves to the
// new name. Queue, peers, config, and joined state are untouched.
//
// Crash safety: the database moves first, then the identity file
// is atomically replaced. A crash in between leaves identity=old,
// database=new, previous_member=old, which Open recognizes and
// completes by rewriting the identity file — the member is never
// stranded with a mismatched pair.

// PreviousMember returns the name this member was renamed from,
// "" if never renamed. Mail addressed to it is still accepted
// and opened (it was sealed to the same keys under that name).
func (c *Client) PreviousMember() string {
	previous, _ := c.meta("previous_member")
	return previous
}

// Rename moves the local identity and database from the expected
// current name to the new name. It refuses when the expected
// name does not match (a stale instruction must never rename
// whoever this client actually is), when the new name is the
// maestro's, or when it collides with a pinned peer.
func (c *Client) Rename(from, to string) (oldFingerprint, newFingerprint string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if from != c.Member() {
		return "", "", fmt.Errorf(
			"client: rename expects current name %q, this client is %q; refusing", from, c.Member())
	}
	if !protocol.ValidMemberName(to) {
		return "", "", fmt.Errorf("client: invalid member name %q", to)
	}
	if to == from {
		return "", "", fmt.Errorf("client: %q is already the member name", to)
	}
	if to == c.maestroName {
		return "", "", fmt.Errorf("client: %q is the pinned maestro name", to)
	}
	if _, pinned, err := c.peer(to); err != nil {
		return "", "", err
	} else if pinned {
		return "", "", fmt.Errorf("client: %q is already a pinned peer; refusing to take its name", to)
	}
	renamed, err := c.identity.Renamed(to)
	if err != nil {
		return "", "", err
	}
	exported, err := renamed.ExportPrivate()
	if err != nil {
		return "", "", err
	}
	now := c.now().UTC()
	// Database first: Open completes a crash-interrupted rename
	// from previous_member (see above).
	if err := c.tx(func(tx *sql.Tx) error {
		if err := setMetaTx(tx, "member", to); err != nil {
			return err
		}
		if err := setMetaTx(tx, "previous_member", from); err != nil {
			return err
		}
		return setMetaTx(tx, "renamed_at", formatTime(now))
	}); err != nil {
		return "", "", err
	}
	if err := writeFileReplace(c.identityPath, exported, 0o600); err != nil {
		return "", "", fmt.Errorf(
			"client: database renamed to %q but identity file replace failed (%w); reopening the client completes the rename", to, err)
	}
	oldFingerprint = c.identity.Fingerprint()
	c.identity = renamed
	c.logger.Info("member renamed locally", "from", from, "to", to,
		"old_fingerprint", oldFingerprint, "new_fingerprint", renamed.Fingerprint())
	return oldFingerprint, renamed.Fingerprint(), nil
}

// completeInterruptedRename finishes a rename whose database move
// committed but whose identity-file replace did not (crash in
// between). Called from Open when identity=previous_member and
// database member differs. Same keys, new name, atomic replace.
func completeInterruptedRename(identity *protocol.Identity, identityPath, member string) (*protocol.Identity, error) {
	renamed, err := identity.Renamed(member)
	if err != nil {
		return nil, err
	}
	exported, err := renamed.ExportPrivate()
	if err != nil {
		return nil, err
	}
	if err := writeFileReplace(identityPath, exported, 0o600); err != nil {
		return nil, fmt.Errorf("client: complete interrupted rename to %q: %w", member, err)
	}
	return renamed, nil
}

// writeFileReplace atomically replaces a secret file: temp file
// in the same directory (0600, fsync), rename over, directory
// fsync. A crash leaves either the old or the new file, never a
// torn one.
func writeFileReplace(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".rename-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	return syncDir(dir)
}

// RenamePeer re-pins a renamed peer under its new name: same
// keys and role, new fingerprint (which the caller must supply
// from the owner channel, exactly like peer-add). Without this,
// mail from the peer's new name is an unknown sender here; mail
// from its old name keeps verifying until the re-pin, then the
// old pin is gone.
func (c *Client) RenamePeer(from, to, fingerprint string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if from == c.maestroName || to == c.maestroName {
		return ErrMaestroPinned
	}
	if !protocol.ValidMemberName(to) {
		return fmt.Errorf("client: invalid member name %q", to)
	}
	if to == c.Member() || to == c.PreviousMember() {
		return fmt.Errorf("client: cannot pin own identity as a peer")
	}
	peer, ok, err := c.peer(from)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownPeer, from)
	}
	if _, exists, err := c.peer(to); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("%w: %s", ErrPeerExists, to)
	}
	pub := peer.Identity
	pub.Member = to
	fp, err := pub.Fingerprint()
	if err != nil {
		return err
	}
	if fingerprint == "" || fingerprint != fp {
		return fmt.Errorf("client: renamed peer %q fingerprint %s does not match the supplied fingerprint", to, fp)
	}
	_, err = c.db.Exec(
		`UPDATE peers SET member = ?, fingerprint = ?, updated_at = ? WHERE member = ?`,
		to, fp, c.now().UTC().UnixNano(), from)
	return err
}
