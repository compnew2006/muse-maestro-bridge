package store

import (
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
)

// Announce and heartbeat freshness are recorded separately: presence
// reporting must show each signal's own age, not one merged last-seen.
func TestTouchAnnounceAndHeartbeatRecordedSeparately(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker, err := protocol.GenerateIdentity("worker-a", protocol.RoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	if _, err := st.RegisterMember(worker.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	member, _, err := st.GetMember("worker-a")
	if err != nil {
		t.Fatal(err)
	}
	if member.LastAnnounceAt != nil || member.LastHeartbeatAt != nil {
		t.Fatalf("fresh registration claims announce/heartbeat: %+v", member)
	}
	if err := st.TouchAnnounce("worker-a", protocol.CurrentSkillVersion, nil, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchHeartbeat("worker-a", protocol.CurrentSkillVersion, t0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	member, _, err = st.GetMember("worker-a")
	if err != nil {
		t.Fatal(err)
	}
	if member.LastAnnounceAt == nil || !member.LastAnnounceAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("last announce = %v, want %v", member.LastAnnounceAt, t0.Add(time.Minute))
	}
	if member.LastHeartbeatAt == nil || !member.LastHeartbeatAt.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("last heartbeat = %v, want %v", member.LastHeartbeatAt, t0.Add(5*time.Minute))
	}
	if member.LastSeenAt == nil || !member.LastSeenAt.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("last seen = %v, want heartbeat time", member.LastSeenAt)
	}
	// A later announce does not rewrite the heartbeat time.
	if err := st.TouchAnnounce("worker-a", protocol.CurrentSkillVersion, nil, t0.Add(9*time.Minute)); err != nil {
		t.Fatal(err)
	}
	member, _, _ = st.GetMember("worker-a")
	if !member.LastHeartbeatAt.Equal(t0.Add(5*time.Minute)) ||
		!member.LastAnnounceAt.Equal(t0.Add(9*time.Minute)) {
		t.Fatalf("announce rewrote heartbeat: %+v", member)
	}
}
