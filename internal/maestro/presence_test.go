package maestro

import (
	"context"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

func presenceByName(t *testing.T, rows []MemberPresence, name string) MemberPresence {
	t.Helper()
	for _, row := range rows {
		if row.Member.Name == name {
			return row
		}
	}
	t.Fatalf("presence row for %s missing in %+v", name, rows)
	return MemberPresence{}
}

// Presence states follow the documented thresholds: present = seen
// within the dispatch window (15m default), stale = within the stale
// window (1h default), absent = older, never seen, or revoked.
func TestPresenceStatesAndThresholds(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)

	// worker-a heartbeats at t0+50m; reviewer-a only announced at t0.
	if err := f.st.TouchAnnounce("reviewer-a", protocol.CurrentSkillVersion, nil, t0); err != nil {
		t.Fatal(err)
	}
	if err := f.st.TouchHeartbeat("worker-a", protocol.CurrentSkillVersion, t0.Add(50*time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(55 * time.Minute)
	rows, err := f.svc.Presence()
	if err != nil {
		t.Fatal(err)
	}
	worker := presenceByName(t, rows, "worker-a")
	if worker.State != PresencePresent {
		t.Fatalf("worker state = %s, want present (heartbeat 5m ago)", worker.State)
	}
	if worker.HeartbeatAge == nil || *worker.HeartbeatAge != 5*time.Minute {
		t.Fatalf("worker heartbeat age = %v, want 5m", worker.HeartbeatAge)
	}
	reviewer := presenceByName(t, rows, "reviewer-a")
	if reviewer.State != PresenceStale {
		t.Fatalf("reviewer state = %s, want stale (announce 55m ago)", reviewer.State)
	}
	if reviewer.AnnounceAge == nil || *reviewer.AnnounceAge != 55*time.Minute {
		t.Fatalf("reviewer announce age = %v, want 55m", reviewer.AnnounceAge)
	}
	if reviewer.HeartbeatAge != nil {
		t.Fatalf("reviewer heartbeat age = %v, want never", reviewer.HeartbeatAge)
	}
	if !reviewer.Member.Confirmed || reviewer.Member.CurrentRole != protocol.RoleReviewer {
		t.Fatalf("reviewer row = %+v, want confirmed reviewer", reviewer.Member)
	}

	// Past the stale window both are absent; revoked is absent at once.
	f.now = t0.Add(2 * time.Hour)
	rows, err = f.svc.Presence()
	if err != nil {
		t.Fatal(err)
	}
	if got := presenceByName(t, rows, "worker-a").State; got != PresenceAbsent {
		t.Fatalf("worker state at +2h = %s, want absent", got)
	}
	if err := f.st.TouchHeartbeat("worker-a", protocol.CurrentSkillVersion, f.now); err != nil {
		t.Fatal(err)
	}
	if err := f.st.RevokeMember("worker-a", "owner", "test", f.now); err != nil {
		t.Fatal(err)
	}
	rows, err = f.svc.Presence()
	if err != nil {
		t.Fatal(err)
	}
	if got := presenceByName(t, rows, "worker-a").State; got != PresenceAbsent {
		t.Fatalf("revoked worker state = %s, want absent", got)
	}
}

// Available-queue dispatch goes to present members only: a stale
// candidate (seen 30m ago, past the 15m dispatch window) is skipped
// even when free, and the task waits visibly instead.
func TestDispatchSkipsStaleMember(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	// Both candidates last seen at registration (t0); at t0+30m both
	// are stale, so the available task must wait, not dispatch.
	f.now = t0.Add(30 * time.Minute)
	params := assignParams("task-avail-stale", "", task.SideEffectRepeatable)
	params.Candidates = []string{"worker-a", "reviewer-a"}
	created, err := f.svc.AssignTask(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if created.State != store.TaskAvailable || created.Assignee != "" {
		t.Fatalf("created = %+v, want waiting in available queue", created)
	}
	// worker-a heartbeats (present again); dispatch picks worker-a.
	if err := f.st.TouchHeartbeat("worker-a", protocol.CurrentSkillVersion, f.now); err != nil {
		t.Fatal(err)
	}
	dispatched, err := f.svc.DispatchAvailable(ctx)
	if err != nil || dispatched != 1 {
		t.Fatalf("dispatched = %d err=%v", dispatched, err)
	}
	got, _, _ := f.st.GetTask("task-avail-stale")
	if got.Assignee != "worker-a" {
		t.Fatalf("assignee = %q, want present worker-a", got.Assignee)
	}
}

// A member who goes absent with a running task is noted to the maestro through
// CheckStuck with an explicit member_absent reason and alert; the
// task is never silently reassigned — the assignee stays recorded
// until the maestro reassigns after the note to the maestro.
func TestAbsentMemberRunningTaskEscalatesNotReassigned(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-absent", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-acc-absent", protocol.MessageTaskAccept,
		"task-absent", []byte(`{"accepted":true,"plan_revision":1}`))
	// Progress is fresh but the member then vanishes: last seen is
	// backdated past the absent window while progress stays recent,
	// so only the absence rule ca note to the maestro this task.
	f.now = t0.Add(110 * time.Minute)
	f.submitFrom(t, f.worker, "env-prog-absent", protocol.MessageTaskProgress,
		"task-absent", []byte(`{"state":"running","done":"half","next":"rest","plan_revision":1}`))
	if err := f.st.TouchMember("worker-a", "", nil, t0); err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(111 * time.Minute)
	escalated, err := f.svc.CheckStuck(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(escalated) != 1 || escalated[0].ID != "task-absent" {
		t.Fatalf("noted to the maestro = %+v, want task-absent", escalated)
	}
	got, _, _ := f.st.GetTask("task-absent")
	if got.State != store.TaskStuck || got.StuckReason != "member_absent" {
		t.Fatalf("task = state %s reason %q, want stuck/member_absent", got.State, got.StuckReason)
	}
	if got.Assignee != "worker-a" {
		t.Fatalf("assignee = %q; absence must not silently reassign", got.Assignee)
	}
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, alert := range alerts {
		if alert.Kind == "task_stuck" && strings.Contains(alert.Detail, "task-absent") &&
			strings.Contains(alert.Detail, "member_absent") {
			found = true
		}
	}
	if !found {
		t.Fatalf("member_absent stuck alert missing: %+v", alerts)
	}
	// Presence shows the running task on the absent member's row
	// before note to the maestro would also be visible; after note to the maestro the
	// task still lists as in flight for worker-a.
	rows, err := f.svc.Presence()
	if err != nil {
		t.Fatal(err)
	}
	worker := presenceByName(t, rows, "worker-a")
	if worker.State != PresenceAbsent {
		t.Fatalf("worker state = %s, want absent", worker.State)
	}
	if len(worker.RunningTasks) != 1 || worker.RunningTasks[0].ID != "task-absent" {
		t.Fatalf("worker running tasks = %+v", worker.RunningTasks)
	}
}

// Any authenticated envelope from a member refreshes last-seen (but
// not the announce/heartbeat stamps): a member actively reporting
// progress is present even without a heartbeat daemon.
func TestMemberActivityRefreshesPresence(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-activity", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(50 * time.Minute)
	f.submitFrom(t, f.worker, "env-acc-activity", protocol.MessageTaskAccept,
		"task-activity", []byte(`{"accepted":true,"plan_revision":1}`))
	rows, err := f.svc.Presence()
	if err != nil {
		t.Fatal(err)
	}
	worker := presenceByName(t, rows, "worker-a")
	if worker.State != PresencePresent {
		t.Fatalf("worker state = %s, want present after accept envelope", worker.State)
	}
	if worker.HeartbeatAge != nil || worker.AnnounceAge != nil {
		t.Fatalf("activity forged announce/heartbeat stamps: %+v", worker)
	}
}

// A replayed heartbeat (or announce) envelope must not revive an
// absent member: presence stamps move only on a genuinely new
// envelope, never on a duplicate redelivery a relay can replay.
// Regression for the PR #20 review blocker.
func TestReplayedHeartbeatDoesNotRevivePresence(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	hb, err := protocol.NewHeartbeatEnvelope(f.worker, f.maestro.Public(),
		protocol.HeartbeatPayload{SkillVersion: protocol.CurrentSkillVersion},
		"env-hb-replay", "env-hb-replay", t0)
	if err != nil {
		t.Fatal(err)
	}
	announce, err := protocol.NewAnnounceEnvelope(f.reviewer, "maestro",
		"env-ann-replay", "env-ann-replay", protocol.CurrentSkillVersion, nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range []protocol.Envelope{hb, announce} {
		res, err := f.svc.Submit(ctx, env)
		if err != nil || res.Duplicate {
			t.Fatalf("first submit %s: res=%+v err=%v", env.ID, res, err)
		}
	}

	// Both members go absent; an absence alert is open for worker-a.
	f.now = t0.Add(2 * time.Hour)
	if _, _, err := f.st.RaiseAlert("member_absent", "worker-a", "gone", f.now, time.Hour); err != nil {
		t.Fatal(err)
	}
	rows, err := f.svc.Presence()
	if err != nil {
		t.Fatal(err)
	}
	if got := presenceByName(t, rows, "worker-a").State; got != PresenceAbsent {
		t.Fatalf("worker state before replay = %s, want absent", got)
	}

	// Replay the exact same envelopes two hours later.
	for _, env := range []protocol.Envelope{hb, announce} {
		res, err := f.svc.Submit(ctx, env)
		if err != nil {
			t.Fatalf("replay %s: %v", env.ID, err)
		}
		if !res.Duplicate {
			t.Fatalf("replay %s: Duplicate = false, want true", env.ID)
		}
	}

	rows, err = f.svc.Presence()
	if err != nil {
		t.Fatal(err)
	}
	worker := presenceByName(t, rows, "worker-a")
	if worker.State != PresenceAbsent {
		t.Fatalf("replayed heartbeat revived worker: state = %s, want absent", worker.State)
	}
	if worker.Member.LastHeartbeatAt == nil || !worker.Member.LastHeartbeatAt.Equal(t0) {
		t.Fatalf("last_heartbeat_at = %v, want unchanged %v", worker.Member.LastHeartbeatAt, t0)
	}
	if worker.Member.LastSeenAt == nil || !worker.Member.LastSeenAt.Equal(t0) {
		t.Fatalf("last_seen_at = %v, want unchanged %v", worker.Member.LastSeenAt, t0)
	}
	reviewer := presenceByName(t, rows, "reviewer-a")
	if reviewer.State != PresenceAbsent {
		t.Fatalf("replayed announce revived reviewer: state = %s, want absent", reviewer.State)
	}
	if reviewer.Member.LastAnnounceAt == nil || !reviewer.Member.LastAnnounceAt.Equal(t0) {
		t.Fatalf("last_announce_at = %v, want unchanged %v", reviewer.Member.LastAnnounceAt, t0)
	}
	// The replay must not clear the absence alert either.
	alerts, err := f.st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, alert := range alerts {
		if alert.Kind == "member_absent" && alert.Member == "worker-a" {
			found = true
		}
	}
	if !found {
		t.Fatalf("replayed heartbeat cleared member_absent alert: %+v", alerts)
	}

	// A genuinely new heartbeat still revives presence.
	fresh, err := protocol.NewHeartbeatEnvelope(f.worker, f.maestro.Public(),
		protocol.HeartbeatPayload{SkillVersion: protocol.CurrentSkillVersion},
		"env-hb-fresh", "env-hb-fresh", f.now)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := f.svc.Submit(ctx, fresh); err != nil || res.Duplicate {
		t.Fatalf("fresh heartbeat: res=%+v err=%v", res, err)
	}
	rows, err = f.svc.Presence()
	if err != nil {
		t.Fatal(err)
	}
	if got := presenceByName(t, rows, "worker-a").State; got != PresencePresent {
		t.Fatalf("worker state after fresh heartbeat = %s, want present", got)
	}
}
