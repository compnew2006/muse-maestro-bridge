package protocol

import (
	"strconv"
	"strings"
)

// Skill versions are announced on every connect (member.announce /
// heartbeat). Sensitive work — execution and review seats —
// requires at least MinSensitiveSkillVersion: 1.10.0 carries the
// Agent Contract Protocol rules (ADR-0008, owner order 2026-12-13)
// on top of the presence/chat.open, signed-update and
// operating-limit rules. A stale member still receives normal work
// and can update; it is never silently trusted with sensitive work
// (ADR-0006 §3).
//
// Rename transition (owner order 2026-12-14): the project is now
// WakilMesh, because it works with any assistant that has an
// execution environment, not only Muse. The current skill series
// is wakilmesh/1.24.0 (1.11.0 was the rename series; 1.12.0 adds
// the ADR-0009 allowed_effects contract declaration; 1.13.0 adds
// the effects monitor proposal/decision/confirmation flow; 1.14.0
// adds per-effect one-effect-once owner approval and the owner
// effect freeze; 1.15.0 adds member rename with a reserved
// old name, ADR-0011; 1.16.0 adds the gate-to-effects linkage —
// a result declares executed_effects and the gate compares it
// with the effect log; 1.17.0 adds the evidence access,
// retention, purge, and owner-export rules, ADR-0012; 1.18.0 adds
// finite evidence retention with warning, participant access
// expiry, and signed local-deletion orders/acknowledgements,
// ADR-0013; 1.19.0 adds the self-hosted relay with WebSocket
// push replacing fast polling, ADR-0014; 1.20.0 adds the owner
// exception close for a structurally unreviewable pending result;
// 1.21.0 adds instant join, ADR-0015; 1.21.1 is a wording-only
// team-language pass, no rule change; 1.22.0 adds the team
// board, ADR-0016; 1.23.0 adds the release update broadcast —
// with every release the maestro deploys first, then sends the
// update task to every present member and escalates to the
// owner only past the accept deadline, ADR-0017; 1.24.0 gates
// that broadcast on a published signed manifest — the command
// fetches and checks it before any update task goes out),
// but the
// legacy muse-bridge/ prefix stays
// parseable and comparable during the transition so members still
// announcing muse-bridge/1.10.0 keep sensitive eligibility. Note
// the sequencing: a client binary built before this change cannot
// parse a wakilmesh/ manifest, so rollout is maestro first, then
// member binaries, then wakilmesh-versioned signed updates (or one
// transitional manifest signed as muse-bridge/1.11.0, which both
// parsers accept and which compares equal to wakilmesh/1.11.0).
// The legacy prefix is dropped only after every live member
// announces the new series.
const (
	CurrentSkillVersion      = "wakilmesh/1.24.0"
	MinSensitiveSkillVersion = "wakilmesh/1.10.0"
	// MinEvidenceDeleteSkillVersion is the first skill whose
	// client parses evidence.delete/evidence.deleted (ADR-0013).
	// The maestro never sends a deletion order below it: an older
	// client would reject the unknown type, so the order stays
	// recorded as blocked until the member updates.
	MinEvidenceDeleteSkillVersion = "wakilmesh/1.18.0"
	// MinTeamBoardSkillVersion is the first skill whose client
	// parses team.board_request/team.board (ADR-0016). The board
	// is only sent as an answer to a request, so a requester
	// necessarily runs a client that speaks it; the constant
	// documents the floor and gates any future maestro-initiated
	// board send, which must never go below it.
	MinTeamBoardSkillVersion = "wakilmesh/1.22.0"
	skillVersionPrefix       = "wakilmesh/"
	legacySkillVersionPrefix = "muse-bridge/"
)

// ParseSkillVersion parses "wakilmesh/X.Y.Z" (prefix optional; the
// legacy "muse-bridge/" prefix is also accepted during the rename
// transition). Any other prefix is rejected.
func ParseSkillVersion(v string) ([3]int, bool) {
	v = strings.TrimSpace(v)
	// Strip at most one series prefix: a doubled prefix such as
	// "wakilmesh/muse-bridge/1.10.0" must not parse.
	if strings.HasPrefix(v, skillVersionPrefix) {
		v = strings.TrimPrefix(v, skillVersionPrefix)
	} else {
		v = strings.TrimPrefix(v, legacySkillVersionPrefix)
	}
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
// is not a parseable skill version. Comparison is numeric across
// the rename: muse-bridge/1.10.0 < wakilmesh/1.18.0.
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
// During the rename transition both series count at the same
// numeric floor: muse-bridge/1.10.0 and wakilmesh/1.18.0 pass,
// muse-bridge/1.9.0 and below do not.
func SkillAllowsSensitive(v string) bool {
	cmp, ok := CompareSkillVersions(v, MinSensitiveSkillVersion)
	return ok && cmp >= 0
}

// SkillSupportsEvidenceDelete reports whether the announced
// version parses the ADR-0013 deletion order/ack types.
func SkillSupportsEvidenceDelete(v string) bool {
	cmp, ok := CompareSkillVersions(v, MinEvidenceDeleteSkillVersion)
	return ok && cmp >= 0
}

// SkillSupportsTeamBoard reports whether the announced version
// parses the ADR-0016 team board types.
func SkillSupportsTeamBoard(v string) bool {
	cmp, ok := CompareSkillVersions(v, MinTeamBoardSkillVersion)
	return ok && cmp >= 0
}
