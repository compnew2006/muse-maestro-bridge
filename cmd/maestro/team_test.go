package main

import (
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
)

// `maestro team` prints the board members see: confirmed roster
// with roles and presence, current tasks, sensitive work as a
// plain marker. Pending members do not appear.
func TestTeamCLI(t *testing.T) {
	c := newCLI(t)
	c.init()
	st, err := store.Open(c.db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, spec := range []struct {
		name    string
		role    protocol.Role
		confirm bool
	}{
		{"worker-a", protocol.RoleWorker, true},
		{"pending-a", protocol.RoleWorker, false},
	} {
		identity, err := protocol.GenerateIdentity(spec.name, spec.role)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.RegisterMember(identity.Public(), protocol.CurrentSkillVersion, nil, "owner", now); err != nil {
			t.Fatal(err)
		}
		if spec.confirm {
			if err := st.ConfirmFingerprint(spec.name, identity.Fingerprint(), "owner", now); err != nil {
				t.Fatal(err)
			}
			if err := st.TouchHeartbeat(spec.name, protocol.CurrentSkillVersion, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	st.Close()

	out := c.mustRun("team", "--db", c.db)
	for _, want := range []string{
		"team board generated", "worker-a role=worker presence=present",
		"current task: none", "maestro role=maestro presence=present",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("team output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "pending-a") {
		t.Fatalf("pending member on team board:\n%s", out)
	}
}
