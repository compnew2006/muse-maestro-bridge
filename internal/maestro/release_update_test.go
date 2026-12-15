package maestro

import (
	"context"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
)

const testUpdateFingerprint = "AAAA-BBBB-CCCC-DDDD-EEEE-FFFF-0000-1111-2222-3333-4444-5555-6666-7777-8888-9999"

func releaseParams() ReleaseUpdateParams {
	return ReleaseUpdateParams{
		Source:            "https://github.com/compnew2006/wakilmesh/releases/tag/v1.23.0",
		ManifestURL:       "https://github.com/compnew2006/wakilmesh/releases/download/v1.23.0/wakilmesh-1.23.0-manifest.json",
		UpdateFingerprint: testUpdateFingerprint,
		RelayURL:          "https://relay.example.com",
	}
}

// The broadcast goes to present members announcing an older
// skill, skips members already current and members not present
// (visibly), and the brief carries the official source, the
// update-key fingerprint, and the relay (ADR-0017).
func TestBroadcastReleaseUpdateTargetsPresentStaleMembers(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	// worker-a: present, older skill. reviewer-a: present, current.
	if err := f.st.TouchHeartbeat("worker-a", "wakilmesh/1.22.0", t0); err != nil {
		t.Fatal(err)
	}
	if err := f.st.TouchHeartbeat("reviewer-a", protocol.CurrentSkillVersion, t0); err != nil {
		t.Fatal(err)
	}
	outcomes, err := f.svc.BroadcastReleaseUpdate(ctx, releaseParams())
	if err != nil {
		t.Fatal(err)
	}
	byMember := map[string]ReleaseUpdateOutcome{}
	for _, outcome := range outcomes {
		byMember[outcome.Member] = outcome
	}
	worker := byMember["worker-a"]
	if worker.Action != "assigned" {
		t.Fatalf("worker outcome = %+v, want assigned", worker)
	}
	wantID := ReleaseUpdateTaskID("worker-a", protocol.CurrentSkillVersion)
	if worker.TaskID != wantID {
		t.Fatalf("worker task = %s, want %s", worker.TaskID, wantID)
	}
	if worker.Deadline == nil || !worker.Deadline.Equal(t0.Add(DefaultReleaseUpdateRespondWithin)) {
		t.Fatalf("worker deadline = %v, want t0+2h", worker.Deadline)
	}
	if got := byMember["reviewer-a"].Action; got != "already_current" {
		t.Fatalf("reviewer action = %s, want already_current", got)
	}
	stored, found, err := f.st.GetTask(wantID)
	if err != nil || !found {
		t.Fatalf("stored task found=%v err=%v", found, err)
	}
	if stored.State != store.TaskAssigned || stored.Assignee != "worker-a" {
		t.Fatalf("stored task = %+v, want assigned to worker-a", stored)
	}
	for _, want := range []string{
		"https://github.com/compnew2006/wakilmesh/releases/tag/v1.23.0",
		"wakilmesh-1.23.0-manifest.json",
		testUpdateFingerprint,
		"https://relay.example.com",
		protocol.CurrentSkillVersion,
	} {
		if !strings.Contains(string(stored.AssignPayload), want) {
			t.Fatalf("brief missing %q:\n%s", want, stored.AssignPayload)
		}
	}

	// Re-running the same broadcast is a safe retry: same task,
	// same deadline, no second copy.
	f.now = t0.Add(30 * time.Minute)
	if err := f.st.TouchHeartbeat("worker-a", "wakilmesh/1.22.0", f.now); err != nil {
		t.Fatal(err)
	}
	outcomes, err = f.svc.BroadcastReleaseUpdate(ctx, releaseParams())
	if err != nil {
		t.Fatal(err)
	}
	for _, outcome := range outcomes {
		if outcome.Member == "worker-a" {
			if outcome.Action != "already_sent" {
				t.Fatalf("retry action = %s, want already_sent", outcome.Action)
			}
			if outcome.Deadline == nil || !outcome.Deadline.Equal(t0.Add(DefaultReleaseUpdateRespondWithin)) {
				t.Fatalf("retry deadline = %v, want original t0+2h", outcome.Deadline)
			}
		}
	}
}

// A member who is not present gets no task yet and is reported
// skipped, so the maestro re-runs the broadcast on their return
// instead of the update sitting unseen.
func TestBroadcastReleaseUpdateSkipsAbsentMember(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	if err := f.st.TouchHeartbeat("worker-a", "wakilmesh/1.22.0", t0); err != nil {
		t.Fatal(err)
	}
	// 30m later worker-a is stale (past the 15m present window).
	f.now = t0.Add(30 * time.Minute)
	outcomes, err := f.svc.BroadcastReleaseUpdate(context.Background(), releaseParams())
	if err != nil {
		t.Fatal(err)
	}
	for _, outcome := range outcomes {
		if outcome.Member == "worker-a" && outcome.Action != "skipped_not_present" {
			t.Fatalf("worker action = %s, want skipped_not_present", outcome.Action)
		}
	}
	if _, found, _ := f.st.GetTask(ReleaseUpdateTaskID("worker-a", protocol.CurrentSkillVersion)); found {
		t.Fatal("update task created for a member who is not present")
	}
}

// Maestro first is enforced: a broadcast for a version the
// running maestro does not carry is refused, as are a
// credential-carrying source and a malformed fingerprint.
func TestBroadcastReleaseUpdateValidation(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	params := releaseParams()
	params.Version = "wakilmesh/9.9.9"
	if _, err := f.svc.BroadcastReleaseUpdate(ctx, params); err == nil ||
		!strings.Contains(err.Error(), "deploy the maestro binary first") {
		t.Fatalf("future version err = %v, want maestro-first refusal", err)
	}
	params = releaseParams()
	params.Source = "https://user:pass@example.com/release"
	if _, err := f.svc.BroadcastReleaseUpdate(ctx, params); err == nil {
		t.Fatal("credential source accepted")
	}
	params = releaseParams()
	params.Source = "https://example.com/release?token=abc"
	if _, err := f.svc.BroadcastReleaseUpdate(ctx, params); err == nil {
		t.Fatal("query source accepted")
	}
	params = releaseParams()
	params.UpdateFingerprint = "not-a-fingerprint"
	if _, err := f.svc.BroadcastReleaseUpdate(ctx, params); err == nil {
		t.Fatal("bad fingerprint accepted")
	}
	params = releaseParams()
	params.RelayURL = "http://relay.example.com"
	if _, err := f.svc.BroadcastReleaseUpdate(ctx, params); err == nil {
		t.Fatal("non-https relay accepted")
	}
	params = releaseParams()
	params.RespondWithin = time.Minute
	if _, err := f.svc.BroadcastReleaseUpdate(ctx, params); err == nil {
		t.Fatal("too-short respond window accepted")
	}
}

// Escalation: no alert before the deadline; past it, one
// release_update_overdue alert for the owner; announcing the
// new skill clears it. Status judges done by announcement.
func TestReleaseUpdateOverdueEscalatesAndClears(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if err := f.st.TouchHeartbeat("worker-a", "wakilmesh/1.22.0", t0); err != nil {
		t.Fatal(err)
	}
	params := releaseParams()
	params.RespondWithin = time.Hour
	if _, err := f.svc.BroadcastReleaseUpdate(ctx, params); err != nil {
		t.Fatal(err)
	}

	overdueAlerts := func() int {
		alerts, err := f.st.ListAlerts(true)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, alert := range alerts {
			if alert.Kind == releaseUpdateOverdueAlert && alert.Member == "worker-a" {
				count++
			}
		}
		return count
	}

	f.now = t0.Add(30 * time.Minute)
	if _, err := f.svc.CheckAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	if overdueAlerts() != 0 {
		t.Fatal("overdue alert before the deadline")
	}

	f.now = t0.Add(61 * time.Minute)
	raised, err := f.svc.CheckAlerts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, alert := range raised {
		if alert.Kind == releaseUpdateOverdueAlert && alert.Member == "worker-a" {
			found = true
		}
	}
	if !found || overdueAlerts() != 1 {
		t.Fatalf("raised = %+v, open overdue = %d, want one release_update_overdue", raised, overdueAlerts())
	}
	rows, err := f.svc.ReleaseUpdateStatus("")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Member == "worker-a" && (!row.Overdue || row.Done) {
			t.Fatalf("status row = %+v, want overdue and not done", row)
		}
	}

	// The member updates and announces the new skill: done, and
	// the owner alert clears on the next check.
	if err := f.st.TouchAnnounce("worker-a", protocol.CurrentSkillVersion, nil, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CheckAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	if overdueAlerts() != 0 {
		t.Fatal("overdue alert still open after the new announcement")
	}
	rows, err = f.svc.ReleaseUpdateStatus("")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Member == "worker-a" && (!row.Done || row.Overdue) {
			t.Fatalf("status row = %+v, want done and not overdue", row)
		}
	}
}

// The update task stays acceptable for its whole advertised
// window: the generic 15-minute accept timeout must not move it
// to stuck at 30 minutes when the brief promised 2 hours, or a
// member accepting inside the window would be refused. Past the
// deadline it goes stuck, and a rebroadcast resumes and
// re-offers the brief (action resent) instead of reporting
// already_sent for a brief that may never have arrived.
func TestReleaseUpdateAcceptWindowAndResend(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if err := f.st.TouchHeartbeat("worker-a", "wakilmesh/1.22.0", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.BroadcastReleaseUpdate(ctx, releaseParams()); err != nil {
		t.Fatal(err)
	}
	taskID := ReleaseUpdateTaskID("worker-a", protocol.CurrentSkillVersion)

	f.now = t0.Add(30 * time.Minute)
	if err := f.st.TouchHeartbeat("worker-a", "wakilmesh/1.22.0", f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CheckAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	stored, found, err := f.st.GetTask(taskID)
	if err != nil || !found {
		t.Fatalf("task found=%v err=%v", found, err)
	}
	if stored.State != store.TaskAssigned {
		t.Fatalf("state at +30m = %s, want assigned (accept window open until +2h)", stored.State)
	}

	// Past the deadline: stuck + overdue. Rebroadcast resumes
	// and re-offers.
	f.now = t0.Add(2*time.Hour + time.Minute)
	if err := f.st.TouchHeartbeat("worker-a", "wakilmesh/1.22.0", f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CheckAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	stored, _, _ = f.st.GetTask(taskID)
	if stored.State != store.TaskStuck {
		t.Fatalf("state past deadline = %s, want stuck", stored.State)
	}
	outcomes, err := f.svc.BroadcastReleaseUpdate(ctx, releaseParams())
	if err != nil {
		t.Fatal(err)
	}
	for _, outcome := range outcomes {
		if outcome.Member == "worker-a" && outcome.Action != "resent" {
			t.Fatalf("rebroadcast action = %s, want resent", outcome.Action)
		}
	}
	stored, _, _ = f.st.GetTask(taskID)
	if stored.State != store.TaskAssigned {
		t.Fatalf("state after rebroadcast = %s, want assigned again", stored.State)
	}
}

func TestParseReleaseUpdateTaskID(t *testing.T) {
	member, version, ok := parseReleaseUpdateTaskID("wakilmesh-update-member-b-1-22-0")
	if !ok || member != "member-b" || version != "wakilmesh/1.22.0" {
		t.Fatalf("parse = %q %q %v", member, version, ok)
	}
	if _, _, ok := parseReleaseUpdateTaskID("task-123"); ok {
		t.Fatal("foreign task id parsed as update task")
	}
}

// A broadcast without a published signed manifest is refused
// before any task is assigned (v1.23.0 shipped without one and
// a member rightly declined the unsigned update).
func TestBroadcastReleaseUpdateRequiresManifestURL(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	params := releaseParams()
	params.ManifestURL = ""
	if _, err := f.svc.BroadcastReleaseUpdate(context.Background(), params); err == nil ||
		!strings.Contains(err.Error(), "--manifest-url") {
		t.Fatalf("err = %v, want manifest-url refusal", err)
	}
}

func TestPublicHostAndManifestURLGuard(t *testing.T) {
	for _, host := range []string{"localhost", "localhost.", "x.localhost",
		"127.0.0.1", "10.0.0.1", "192.168.1.1", "169.254.1.1",
		"0.0.0.0", "0.0.0.1", "::", "::1", "100.64.0.1", "224.0.0.1", "",
		"2130706433", "127.1", "0177.0.0.1", "0x7f000001", "fe80::1%eth0"} {
		if PublicHost(host) {
			t.Fatalf("PublicHost(%q) = true, want false", host)
		}
	}
	for _, host := range []string{"github.com", "8.8.8.8", "100.128.0.1"} {
		if !PublicHost(host) {
			t.Fatalf("PublicHost(%q) = false, want true", host)
		}
	}
	params := releaseParams()
	params.ManifestURL = "https://127.0.0.1/manifest.json"
	if err := params.Validate(); err == nil {
		t.Fatal("loopback manifest URL validated")
	}
	params = releaseParams()
	params.Source = "http://example.com/release"
	if err := params.Validate(); err == nil {
		t.Fatal("bad source validated")
	}
}
