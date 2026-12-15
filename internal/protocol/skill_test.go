package protocol

import "testing"

func TestSkillVersionSensitiveFloor(t *testing.T) {
	if CurrentSkillVersion != "wakilmesh/1.23.0" {
		t.Fatalf("current=%q", CurrentSkillVersion)
	}
	if MinSensitiveSkillVersion != "wakilmesh/1.10.0" {
		t.Fatalf("min=%q", MinSensitiveSkillVersion)
	}
	for _, tc := range []struct {
		v    string
		want bool
	}{
		// New WakilMesh series.
		{"wakilmesh/1.15.0", true}, {"wakilmesh/1.15.0", true},
		{"wakilmesh/1.10.0", true},
		{"wakilmesh/1.9.0", false}, {"wakilmesh/1.8.0", false},
		// Legacy series stays eligible during the rename transition.
		{"muse-bridge/1.10.0", true}, {"muse-bridge/1.11.0", true},
		{"muse-bridge/1.9.0", false},
		{"muse-bridge/1.8.0", false}, {"muse-bridge/1.7.0", false},
		// Garbage and foreign prefixes never pass.
		{"skill-1", false}, {"", false}, {"wakilmesh/2", false},
		{"muse-bridge/2", false}, {"evil/9.9.9", false},
		{"wakilmesh/latest", false},
		// Doubled prefixes never parse, either order.
		{"wakilmesh/muse-bridge/1.10.0", false},
		{"muse-bridge/wakilmesh/1.15.0", false},
		{"wakilmesh/wakilmesh/1.15.0", false},
		// Bare numeric versions stay parseable (pre-existing
		// prefix-optional behavior, pinned here).
		{"1.10.0", true}, {"1.9.0", false},
	} {
		if got := SkillAllowsSensitive(tc.v); got != tc.want {
			t.Errorf("SkillAllowsSensitive(%q)=%v want %v", tc.v, got, tc.want)
		}
	}
}

func TestSkillVersionCompareAcrossRename(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"muse-bridge/1.10.0", "wakilmesh/1.15.0", -1},
		{"wakilmesh/1.15.0", "muse-bridge/1.10.0", 1},
		{"muse-bridge/1.10.0", "wakilmesh/1.10.0", 0},
		{"wakilmesh/1.15.0", "wakilmesh/1.15.0", 0},
	} {
		got, ok := CompareSkillVersions(tc.a, tc.b)
		if !ok || got != tc.want {
			t.Errorf("CompareSkillVersions(%q,%q)=%d,%v want %d,true", tc.a, tc.b, got, ok, tc.want)
		}
	}
	if _, ok := CompareSkillVersions("evil/1.0.0", "wakilmesh/1.15.0"); ok {
		t.Error("foreign prefix parsed as skill version")
	}
}

func TestSkillSupportsEvidenceDelete(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want bool
	}{
		{"wakilmesh/1.18.0", true}, {"wakilmesh/1.19.0", true}, {"wakilmesh/1.20.0", true}, {"wakilmesh/1.21.1", true}, {"wakilmesh/1.22.0", true}, {"wakilmesh/1.23.0", true},
		{"wakilmesh/1.17.0", false}, {"wakilmesh/1.10.0", false},
		{"muse-bridge/1.18.0", true}, // legacy prefix compares by version, like the sensitive floor {"", false}, {"garbage", false},
	} {
		if got := SkillSupportsEvidenceDelete(tc.v); got != tc.want {
			t.Errorf("SkillSupportsEvidenceDelete(%q)=%v want %v", tc.v, got, tc.want)
		}
	}
	if MinEvidenceDeleteSkillVersion != "wakilmesh/1.18.0" {
		t.Fatalf("min evidence delete=%q", MinEvidenceDeleteSkillVersion)
	}
}

func TestSkillSupportsTeamBoard(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want bool
	}{
		{"wakilmesh/1.22.0", true}, {"wakilmesh/1.23.0", true},
		{"wakilmesh/1.21.1", false}, {"wakilmesh/1.10.0", false},
		{"", false}, {"garbage", false},
	} {
		if got := SkillSupportsTeamBoard(tc.v); got != tc.want {
			t.Errorf("SkillSupportsTeamBoard(%q)=%v want %v", tc.v, got, tc.want)
		}
	}
	if MinTeamBoardSkillVersion != "wakilmesh/1.22.0" {
		t.Fatalf("min team board=%q", MinTeamBoardSkillVersion)
	}
}
