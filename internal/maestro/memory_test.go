package maestro

import (
	"context"
	"testing"

	"muse-maestro-bridge/internal/protocol"
)

// First proof shape (owner's chosen test, local): a memory question
// between two members and a structured answer back, both traced at
// the maestro with metadata only; a later result citing the answer
// is measured as reuse; a duplicate result does not double-count.
func TestMemoryExchangeTracedAndReuseMeasured(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	ask := sealedEnv(t, f.worker, f.reviewer.Public(), "ask-1", protocol.MessageMemoryAsk, "task-1",
		[]byte(`{"question":"q","why_needed":"w","task_id":"task-1"}`), t0)
	if _, err := f.svc.Submit(ctx, ask); err != nil {
		t.Fatal(err)
	}
	answer := sealedEnv(t, f.reviewer, f.worker.Public(), "ans-1", protocol.MessageMemoryAnswer, "task-1",
		[]byte(`{"ask_id":"ask-1","answer":"scoped","source":"note","date":"2026-12-10","confidence":"high","scope":"pairwise"}`), t0)
	if _, err := f.svc.Submit(ctx, answer); err != nil {
		t.Fatal(err)
	}
	// Later work cites the answer: reuse, recorded from the result
	// the maestro can open.
	result := sealedEnv(t, f.worker, f.maestro.Public(), "res-1", protocol.MessageTaskResult, "task-1",
		[]byte(`{"outcome":"done","evidence":"e","open_risks":[],"cited_insights":["ans-1"]}`), t0)
	if _, err := f.svc.Submit(ctx, result); err != nil {
		t.Fatal(err)
	}
	if res, err := f.svc.Submit(ctx, result); err != nil || !res.Duplicate {
		t.Fatalf("duplicate result: %+v err=%v", res, err)
	}
	stats, err := f.st.MemoryReuseStats()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Asks != 1 || stats.Answers != 1 || stats.Citations != 1 ||
		stats.ReusedAnswers != 1 || stats.IgnoredAnswers != 0 {
		t.Fatalf("stats wrong: %+v", stats)
	}
}

// A malformed memory payload addressed to the maestro is refused
// and audited, never queued; a malformed citation list does not
// reject the result itself (Task 7 owns that schema) but is audited
// and records no citation.
func TestMemoryPayloadToMaestroValidated(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	raw := sealedEnv(t, f.worker, f.maestro.Public(), "ans-raw", protocol.MessageMemoryAnswer, "",
		[]byte(`{"ask_id":"a","answer":"x","source":"s","date":"2026-12-10","confidence":"high","scope":"pairwise","raw_record":"transcript"}`), t0)
	if _, err := f.svc.Submit(ctx, raw); err == nil {
		t.Fatal("raw-carrying answer to maestro accepted")
	}
	if pending, err := f.st.PendingFor("maestro", 10); err != nil || len(pending) != 0 {
		t.Fatalf("rejected answer queued: %v err=%v", pending, err)
	}
	badCite := sealedEnv(t, f.worker, f.maestro.Public(), "res-bad", protocol.MessageTaskResult, "task-1",
		[]byte(`{"outcome":"done","cited_insights":"ans-1"}`), t0)
	if _, err := f.svc.Submit(ctx, badCite); err != nil {
		t.Fatalf("result with malformed citations rejected: %v", err)
	}
	stats, err := f.st.MemoryReuseStats()
	if err != nil || stats.Citations != 0 || stats.Answers != 0 {
		t.Fatalf("stats after malformed citation: %+v err=%v", stats, err)
	}
}

// Maestro-originated memory sends are validated before sealing.
func TestSendAsMaestroValidatesMemory(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, _, err := f.svc.SendAsMaestro(ctx, "worker-a", protocol.MessageMemoryAsk, "",
		protocol.ScopePairwise, "", []byte(`{"question":"q"}`)); err == nil {
		t.Fatal("ask without why_needed sent")
	}
	env, _, err := f.svc.SendAsMaestro(ctx, "worker-a", protocol.MessageMemoryAsk, "",
		protocol.ScopePairwise, "", []byte(`{"question":"q","why_needed":"w"}`))
	if err != nil || env.ID == "" {
		t.Fatalf("valid ask: %+v err=%v", env, err)
	}
}
