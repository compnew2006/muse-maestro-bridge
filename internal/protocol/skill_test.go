package protocol

import "testing"

func TestSkillVersionSensitiveFloor(t *testing.T) {
	if CurrentSkillVersion != "muse-bridge/1.10.0" || MinSensitiveSkillVersion != CurrentSkillVersion {
		t.Fatalf("current=%q min=%q", CurrentSkillVersion, MinSensitiveSkillVersion)
	}
	for _, tc := range []struct {
		v    string
		want bool
	}{
		{"muse-bridge/1.10.0", true}, {"muse-bridge/1.11.0", true},
		{"muse-bridge/1.9.0", false},
		{"muse-bridge/1.8.0", false}, {"muse-bridge/1.7.0", false},
		{"skill-1", false}, {"", false}, {"muse-bridge/2", false},
	} {
		if got := SkillAllowsSensitive(tc.v); got != tc.want {
			t.Errorf("SkillAllowsSensitive(%q)=%v want %v", tc.v, got, tc.want)
		}
	}
}
