package protocol

import (
	"strconv"
	"strings"
)

// Skill versions are announced on every connect (member.announce /
// heartbeat). Sensitive work — execution and review seats —
// requires at least MinSensitiveSkillVersion, the current version:
// 1.10.0 carries the Agent Contract Protocol rules (ADR-0008,
// owner order 2026-12-13) on top of the presence/chat.open,
// signed-update and operating-limit
// rules. A stale member still receives normal work and can update;
// it is never silently trusted with sensitive work (ADR-0006 §3).
const (
	CurrentSkillVersion      = "muse-bridge/1.10.0"
	MinSensitiveSkillVersion = "muse-bridge/1.10.0"
	skillVersionPrefix       = "muse-bridge/"
)

// ParseSkillVersion parses "muse-bridge/X.Y.Z" (prefix optional).
func ParseSkillVersion(v string) ([3]int, bool) {
	v = strings.TrimSpace(strings.TrimPrefix(v, skillVersionPrefix))
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		if p == "" || len(p) > 6 {
			return [3]int{}, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || strconv.Itoa(n) != p {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// CompareSkillVersions returns -1/0/1, or ok=false if either side
// is not a parseable skill version.
func CompareSkillVersions(a, b string) (int, bool) {
	av, aok := ParseSkillVersion(a)
	bv, bok := ParseSkillVersion(b)
	if !aok || !bok {
		return 0, false
	}
	for i := range av {
		if av[i] != bv[i] {
			if av[i] < bv[i] {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

// SkillAllowsSensitive reports whether the announced version may
// take sensitive work. Unparseable or missing versions never do.
func SkillAllowsSensitive(v string) bool {
	cmp, ok := CompareSkillVersions(v, MinSensitiveSkillVersion)
	return ok && cmp >= 0
}
