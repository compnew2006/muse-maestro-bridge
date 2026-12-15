package client

import (
	"encoding/json"
	"errors"
	"fmt"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/update"
)

// Signed updates (Task 13, ADR-0006 §3): the update key is pinned
// at init from the owner's install prompt, separate from the
// maestro identity pin. Verification does not accept unknown-source,
// changed after signing, expired, and downgrading manifests; the highest
// verified version per kind is remembered so replaying an older
// signed manifest is a downgrade even before the local skill
// version string is bumped. Verification never installs anything —
// the install prompt applies files only after this passes and
// announces the update to the owner.

var ErrNoUpdatePin = errors.New("client: no update key pinned (re-run the owner install prompt)")

func (c *Client) updatePin() (update.Public, string, error) {
	raw, _ := c.meta("update_public_key")
	fp, _ := c.meta("update_fingerprint")
	if raw == "" || fp == "" {
		return update.Public{}, "", ErrNoUpdatePin
	}
	var pub update.Public
	if err := json.Unmarshal([]byte(raw), &pub); err != nil {
		return update.Public{}, "", fmt.Errorf("client: stored update pin corrupt: %w", err)
	}
	if err := pub.Validate(); err != nil {
		return update.Public{}, "", err
	}
	return pub, fp, nil
}

// PinUpdateKey pins (or, only with explicit replace from a fresh
// owner install prompt, replaces) the update key. A silent pin
// change is exactly the unknown-source install ADR-0006 forbids.
func (c *Client) PinUpdateKey(pub update.Public, fingerprint string, replace bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := pub.Validate(); err != nil {
		return err
	}
	if fingerprint == "" || pub.Fingerprint() != fingerprint {
		return fmt.Errorf("%w: fingerprint does not match update public key", update.ErrPinMismatch)
	}
	if _, existing, err := c.updatePin(); err == nil && existing != fingerprint && !replace {
		return errors.New("client: update key already pinned with a different fingerprint; replacement needs a fresh owner install prompt (--replace)")
	}
	raw, err := json.Marshal(pub)
	if err != nil {
		return err
	}
	if err := c.setMeta("update_public_key", string(raw)); err != nil {
		return err
	}
	return c.setMeta("update_fingerprint", fingerprint)
}

// VerifyUpdate verifies a signed manifest against the pinned key
// and records the verified version as the downgrade floor.
func (c *Client) VerifyUpdate(m update.Manifest, files map[string][]byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	pub, fp, err := c.updatePin()
	if err != nil {
		return err
	}
	current, _ := c.meta("update_verified_" + m.Kind)
	if m.Kind == "skill" {
		if cfg, err := c.loadConfig(); err == nil && cfg.skillVersion != "" {
			if cmp, ok := protocol.CompareSkillVersions(cfg.skillVersion, current); current == "" || (ok && cmp > 0) {
				current = cfg.skillVersion
			}
		}
	}
	if err := update.Verify(pub, fp, m, current, files, c.now()); err != nil {
		return err
	}
	if cmp, ok := protocol.CompareSkillVersions(m.Version, current); current == "" || !ok || cmp >= 0 || m.Rollback {
		// A signed rollback lowers the floor deliberately; a
		// forward verify raises it. Either way the recorded
		// floor is the last owner-announced verified version.
		return c.setMeta("update_verified_"+m.Kind, m.Version)
	}
	return nil
}
