package store

import (
	"testing"
	"time"

	"wakilmesh/internal/task"
)

func TestClaimWakeItemsDedupAndRenotify(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	if _, _, err := st.RaiseAlert("task_stuck", "worker-a", "stuck", t0, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RaiseAlert("anchor_due", "", "anchor", t0, 0); err != nil {
		t.Fatal(err)
	}
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	if _, _, err := st.MarkStuck("task-1", "accept_timeout", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	items, err := st.ClaimWakeItems(t0.Add(2*time.Hour), 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Alert + stuck task; anchor_due is batch noise, never a wake.
	if len(items) != 2 {
		t.Fatalf("items = %+v, want alert+task", items)
	}
	// Immediate re-poll stays silent: claims dedup.
	items, err = st.ClaimWakeItems(t0.Add(2*time.Hour+time.Minute), 30*time.Minute)
	if err != nil || len(items) != 0 {
		t.Fatalf("re-poll = %+v err=%v, want silent", items, err)
	}
	// Unprocessed items re-wake after the renotify window.
	items, err = st.ClaimWakeItems(t0.Add(3*time.Hour), 30*time.Minute)
	if err != nil || len(items) != 2 {
		t.Fatalf("renotify = %+v err=%v, want both again", items, err)
	}
}
