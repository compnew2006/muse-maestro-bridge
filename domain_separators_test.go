package bridge

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestDomainSeparatorsPinned scans every Go source file for
// cryptographic domain-separator literals and pins the exact set.
//
// The project was renamed Muse–Muse Bridge -> WakilMesh on
// 2026-12-14, but these strings are wire/persisted format, not
// branding: fingerprints, sealed envelopes, invite hashes, audit
// links, and signed manifests hash over them. Renaming any of
// them breaks live members. A rename sweep that touches one must
// fail here, not in production.
func TestDomainSeparatorsPinned(t *testing.T) {
	want := []string{
		"muse-maestro-bridge/audit/v1",
		"muse-maestro-bridge/envelope/v1",
		"muse-maestro-bridge/identity-fingerprint/v1",
		"muse-maestro-bridge/idempotency-envelope-id/v1",
		"muse-maestro-bridge/invite/v1",
		"muse-maestro-bridge/mailbox-client/v1",
		"muse-maestro-bridge/mailbox-forward/v1",
		"muse-maestro-bridge/payload-key/v1",
		"muse-maestro-bridge/payload/v1",
		"muse-maestro-bridge/private-identity/v1",
		"muse-maestro-bridge/queue-acked/v1",
		"muse-maestro-bridge/rotation/v1",
		"muse-maestro-bridge/update-key-fingerprint/v1",
		"muse-maestro-bridge/update-manifest/v1",
	}
	// Any "<word>/<name>/v1" literal in a hash-input position is a
	// candidate separator; module import paths end in package
	// names, never /v1, so they do not match.
	re := regexp.MustCompile(`"([a-z0-9-]+/[a-z0-9-]+/v1)[:\\]`)
	found := map[string]bool{}
	err := filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if strings.HasPrefix(info.Name(), ".") && path != "." {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range re.FindAllSubmatch(raw, -1) {
			found[string(m[1])] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(found))
	for s := range found {
		got = append(got, s)
	}
	sort.Strings(got)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("domain separators changed:\ngot:\n%s\nwant:\n%s",
			strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
