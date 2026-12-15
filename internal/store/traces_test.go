package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
)

func sealedTyped(t *testing.T, from *protocol.Identity, to protocol.PublicIdentity,
	id string, typ protocol.MessageType, task string, scope protocol.Scope, payload string, at time.Time) protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: id, IdempotencyKey: id, From: from.Member(), To: to.Member,
		Type: typ, TaskID: task, Scope: scope,
		Payload: []byte(payload), SentAt: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Seal(from, to); err != nil {
		t.Fatal(err)
	}
	return env
}

// acceptCiting accepts a task.result to the maestro carrying the
// given citations, the way the maestro service submits one.
func acceptCiting(t *testing.T, st *Store, from *protocol.Identity, to protocol.PublicIdentity,
	id, task string, refs ...string) AcceptResult {
	t.Helper()
	env := sealedTyped(t, from, to, id, protocol.MessageTaskResult, task,
		protocol.ScopePairwise, `{"outcome":"done"}`, t0)
	wire, err := protocol.Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.AcceptEnvelopeWithOptions(env, wire, true, false,
		AcceptOptions{Citations: refs}, t0)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func citationTraces(t *testing.T, st *Store) []Trace {
	t.Helper()
	traces, err := st.ListTraces(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []Trace
	for _, tr := range traces {
		if tr.Kind == TraceMemoryCited {
			out = append(out, tr)
		}
	}
	return out
}

// Citation traces are atomic with envelope acceptance: a failure
// mid-acceptance (injected here as a trigger aborting the second
// citation insert) rolls back the dedup record, queue entry and
// first citation with it, so redelivery after the failure records
// every citation exactly once — neither lost behind a duplicate
// verdict nor doubled.
func TestCitationTracesAtomicWithAcceptance(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	env := sealedTyped(t, worker, maestro.Public(), "res-atomic", protocol.MessageTaskResult,
		"task-1", protocol.ScopePairwise, `{"outcome":"done"}`, t0)
	wire, err := protocol.Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	opts := AcceptOptions{Citations: []string{"ans-1", "ans-boom"}}
	if _, err := st.db.Exec(`CREATE TRIGGER fail_citation BEFORE INSERT ON traces
		WHEN NEW.kind = 'memory.cited' AND NEW.ref_envelope_id = 'ans-boom'
		BEGIN SELECT RAISE(ABORT, 'injected citation failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptEnvelopeWithOptions(env, wire, true, false, opts, t0); err == nil {
		t.Fatal("accept with failing citation insert succeeded")
	}
	if got := citationTraces(t, st); len(got) != 0 {
		t.Fatalf("citations survived rolled-back acceptance: %+v", got)
	}
	if pending, err := st.PendingFor("maestro", 10); err != nil || len(pending) != 0 {
		t.Fatalf("envelope queued despite rollback: %v err=%v", pending, err)
	}
	if _, err := st.db.Exec(`DROP TRIGGER fail_citation`); err != nil {
		t.Fatal(err)
	}
	// Redelivery after the failure: fresh acceptance, not a
	// duplicate, and both citations land exactly once.
	res, err := st.AcceptEnvelopeWithOptions(env, wire, true, false, opts, t0)
	if err != nil || res.Duplicate {
		t.Fatalf("redelivery after failure: %+v err=%v", res, err)
	}
	if res, err := st.AcceptEnvelopeWithOptions(env, wire, true, false, opts, t0); err != nil || !res.Duplicate {
		t.Fatalf("second redelivery: %+v err=%v", res, err)
	}
	got := citationTraces(t, st)
	if len(got) != 2 || got[0].RefEnvelopeID != "ans-1" || got[1].RefEnvelopeID != "ans-boom" ||
		got[0].From != "worker-a" || got[0].EnvelopeID != "res-atomic" || got[0].TaskID != "task-1" {
		t.Fatalf("citations after redelivery: %+v", got)
	}
}

// The citation_invalid audit is atomic with acceptance too: a
// failure writing it rolls the acceptance back, redelivery then
// audits exactly once under the authenticated sender, and a
// further redelivery (duplicate) adds no second audit.
func TestCitationInvalidAuditAtomicWithAcceptance(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	env := sealedTyped(t, worker, maestro.Public(), "res-badcite", protocol.MessageTaskResult,
		"task-1", protocol.ScopePairwise, `{"outcome":"done"}`, t0)
	wire, err := protocol.Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	opts := AcceptOptions{CitationInvalid: true}
	if _, err := st.db.Exec(`CREATE TRIGGER fail_citation_audit BEFORE INSERT ON audit
		WHEN NEW.kind = 'memory.citation_invalid'
		BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcceptEnvelopeWithOptions(env, wire, true, false, opts, t0); err == nil {
		t.Fatal("accept with failing citation_invalid audit succeeded")
	}
	if _, err := st.db.Exec(`DROP TRIGGER fail_citation_audit`); err != nil {
		t.Fatal(err)
	}
	res, err := st.AcceptEnvelopeWithOptions(env, wire, true, false, opts, t0)
	if err != nil || res.Duplicate {
		t.Fatalf("redelivery after failure: %+v err=%v", res, err)
	}
	if res, err := st.AcceptEnvelopeWithOptions(env, wire, true, false, opts, t0); err != nil || !res.Duplicate {
		t.Fatalf("second redelivery: %+v err=%v", res, err)
	}
	entries, err := st.AuditEntries(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var audits []AuditEntry
	for _, e := range entries {
		if e.Kind == "memory.citation_invalid" {
			audits = append(audits, e)
		}
	}
	if len(audits) != 1 || audits[0].Actor != "worker-a" || audits[0].Subject != "res-badcite" {
		t.Fatalf("citation_invalid audits: %+v", audits)
	}
	if got := citationTraces(t, st); len(got) != 0 {
		t.Fatalf("malformed citation recorded traces: %+v", got)
	}
}

// Every memory ask/answer/decline and handoff/review edge leaves a
// metadata-only trace at the maestro; duplicates and non-trace
// types do not add traces; no payload text rests in the trace log.
func TestTracesRecordedForMemoryAndHandoff(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, reviewer := seedTeam(t, st)

	ask := sealedTyped(t, worker, reviewer.Public(), "ask-1", protocol.MessageMemoryAsk,
		"task-1", protocol.ScopePairwise, `{"question":"secret-question-text","why_needed":"w"}`, t0)
	accept(t, st, ask, true, true, t0)
	// Identical redelivery: duplicate, no second trace.
	if res := accept(t, st, ask, true, true, t0); !res.Duplicate {
		t.Fatal("redelivery not duplicate")
	}
	answer := sealedTyped(t, reviewer, worker.Public(), "ans-1", protocol.MessageMemoryAnswer,
		"task-1", protocol.ScopePairwise, `{"ask_id":"ask-1","answer":"secret-answer-text"}`, t0)
	accept(t, st, answer, true, true, t0)
	decline := sealedTyped(t, reviewer, worker.Public(), "ref-1", protocol.MessageMemoryRefuse,
		"task-1", protocol.ScopePairwise, `{"ask_id":"ask-2","reason":"sensitive"}`, t0)
	accept(t, st, decline, true, true, t0)
	assign := sealedTyped(t, maestro, worker.Public(), "asg-1", protocol.MessageTaskAssign,
		"task-1", protocol.ScopePairwise, `{"title":"x"}`, t0)
	accept(t, st, assign, true, true, t0)
	verdict := sealedTyped(t, reviewer, maestro.Public(), "vrd-1", protocol.MessageReviewVerdict,
		"task-1", protocol.ScopePairwise, `{"verdict":"accept"}`, t0)
	accept(t, st, verdict, true, false, t0)
	progress := sealedTyped(t, worker, maestro.Public(), "prg-1", protocol.MessageTaskProgress,
		"task-1", protocol.ScopePairwise, `{"state":"half"}`, t0)
	accept(t, st, progress, true, false, t0)

	traces, err := st.ListTraces(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 5 {
		t.Fatalf("traces=%d, want 5 (ask/answer/decline/assign/verdict): %+v", len(traces), traces)
	}
	byKind := map[string]Trace{}
	for _, tr := range traces {
		byKind[tr.Kind] = tr
		blob := tr.Kind + tr.From + tr.To + tr.EnvelopeID + tr.TaskID + tr.RefEnvelopeID
		if strings.Contains(blob, "secret-") {
			t.Fatalf("payload text leaked into trace: %+v", tr)
		}
	}
	askTr := byKind[string(protocol.MessageMemoryAsk)]
	if askTr.From != "worker-a" || askTr.To != "reviewer-a" || askTr.EnvelopeID != "ask-1" ||
		askTr.TaskID != "task-1" || askTr.Scope != protocol.ScopePairwise {
		t.Fatalf("ask trace wrong: %+v", askTr)
	}
	if byKind[string(protocol.MessageReviewVerdict)].To != "maestro" {
		t.Fatalf("verdict trace wrong: %+v", byKind[string(protocol.MessageReviewVerdict)])
	}
	// Paging by seq.
	page, err := st.ListTraces(traces[2].Seq, 2)
	if err != nil || len(page) != 2 || page[0].Seq != traces[3].Seq {
		t.Fatalf("page=%+v err=%v", page, err)
	}
}

// Reuse measurement: answers cited in later work vs ignored.
// Citations of unknown or non-answer envelopes do not inflate the
// reused count; a citation trace is recorded either way so the
// report can show it.
func TestMemoryReuseStats(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, reviewer := seedTeam(t, st)

	for _, id := range []string{"ans-1", "ans-2", "ans-3"} {
		accept(t, st, sealedTyped(t, reviewer, worker.Public(), id, protocol.MessageMemoryAnswer,
			"task-1", protocol.ScopePairwise, `{"ask_id":"ask-1"}`, t0), true, true, t0)
	}
	accept(t, st, sealedTyped(t, worker, reviewer.Public(), "ask-1", protocol.MessageMemoryAsk,
		"task-1", protocol.ScopePairwise, `{"question":"q","why_needed":"w"}`, t0), true, true, t0)
	accept(t, st, sealedTyped(t, reviewer, worker.Public(), "ref-1", protocol.MessageMemoryRefuse,
		"task-1", protocol.ScopePairwise, `{"ask_id":"ask-9","reason":"unknown"}`, t0), true, true, t0)

	// ans-1 cited twice (two later results), ans-2 cited once,
	// ans-3 never; one citation names a non-answer, one unknown.
	for i, ref := range []string{"ans-1", "ans-1", "ans-2", "ask-1", "no-such-answer"} {
		acceptCiting(t, st, worker, maestro.Public(), fmt.Sprintf("res-%d", i+1), "task-2", ref)
	}
	stats, err := st.MemoryReuseStats()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Asks != 1 || stats.Answers != 3 || stats.Refusals != 1 {
		t.Fatalf("exchange counts wrong: %+v", stats)
	}
	if stats.Citations != 5 || stats.ReusedAnswers != 2 || stats.IgnoredAnswers != 1 {
		t.Fatalf("reuse counts wrong: %+v", stats)
	}
	if stats.UnmatchedCitations != 2 {
		t.Fatalf("unmatched citations wrong: %+v", stats)
	}
}

// Traces are append-only like the audit log, and retention deletes
// only expired traces (zero policy keeps everything).
func TestTracesAppendOnlyAndRetention(t *testing.T) {
	st, _ := openTemp(t)
	_, worker, reviewer := seedTeam(t, st)
	old := t0.AddDate(0, 0, -40)
	accept(t, st, sealedTyped(t, worker, reviewer.Public(), "ask-old", protocol.MessageMemoryAsk,
		"", protocol.ScopePairwise, `{"question":"q","why_needed":"w"}`, old), true, true, old)
	accept(t, st, sealedTyped(t, worker, reviewer.Public(), "ask-new", protocol.MessageMemoryAsk,
		"", protocol.ScopePairwise, `{"question":"q","why_needed":"w"}`, t0), true, true, t0)

	if _, err := st.db.Exec(`UPDATE traces SET kind = 'x'`); err == nil {
		t.Fatal("trace update allowed")
	}
	if _, err := st.db.Exec(`DELETE FROM traces`); err == nil {
		t.Fatal("trace delete outside retention allowed")
	}
	// Zero policy: keep forever.
	if _, err := st.ApplyRetention(RetentionPolicy{}, "owner", t0); err != nil {
		t.Fatal(err)
	}
	if traces, _ := st.ListTraces(0, 10); len(traces) != 2 {
		t.Fatalf("zero retention deleted traces: %d", len(traces))
	}
	res, err := st.ApplyRetention(RetentionPolicy{Traces: 30 * 24 * time.Hour}, "owner", t0)
	if err != nil {
		t.Fatal(err)
	}
	if res.TracesDeleted != 1 {
		t.Fatalf("retention traces=%d, want 1", res.TracesDeleted)
	}
	traces, err := st.ListTraces(0, 10)
	if err != nil || len(traces) != 1 || traces[0].EnvelopeID != "ask-new" {
		t.Fatalf("traces after retention: %+v err=%v", traces, err)
	}
}

// A citation by a member outside the answer's scope is counted as a
// scope breach, not quiet reuse: pairwise reaches the pair only,
// private the asker only. (Subteam membership lives in the sealed
// answer, so subteam citations cannot be judged at the maestro.)
func TestMemoryReuseScopeBreach(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, reviewer := seedTeam(t, st)
	accept(t, st, sealedTyped(t, reviewer, worker.Public(), "ans-pair", protocol.MessageMemoryAnswer,
		"", protocol.ScopePairwise, `{"ask_id":"a"}`, t0), true, true, t0)
	accept(t, st, sealedTyped(t, reviewer, worker.Public(), "ans-priv", protocol.MessageMemoryAnswer,
		"", protocol.ScopePrivate, `{"ask_id":"a"}`, t0), true, true, t0)
	// Asker cites both: fine. Answerer cites the private one: breach.
	// A third member (maestro here) cites the pairwise one: breach.
	for i, cite := range []struct {
		from *protocol.Identity
		ref  string
	}{
		{worker, "ans-pair"}, {worker, "ans-priv"},
		{reviewer, "ans-priv"}, {maestro, "ans-pair"},
	} {
		acceptCiting(t, st, cite.from, maestro.Public(), fmt.Sprintf("res-x-%d", i), "task-1", cite.ref)
	}
	stats, err := st.MemoryReuseStats()
	if err != nil {
		t.Fatal(err)
	}
	if stats.ScopeBreachCitations != 2 {
		t.Fatalf("scope breaches=%d, want 2: %+v", stats.ScopeBreachCitations, stats)
	}
}

// Opening a v1 database migrates it to the current schema: newer
// tables appear, version advances, existing data untouched.
func TestSchemaV1MigratesToCurrent(t *testing.T) {
	st, path := openTemp(t)
	seedTeam(t, st)
	// Roll the file back to a v1 shape.
	for _, stmt := range []string{
		`DROP TRIGGER traces_no_update`, `DROP TRIGGER traces_no_delete`,
		`DROP TABLE traces`,
		`DROP TRIGGER task_results_no_delete`, `DROP TABLE task_results`,
		`DROP TABLE tasks`,
		`UPDATE meta SET value = '1' WHERE key = 'schema_version'`,
	} {
		if _, err := st.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var version string
	if err := reopened.db.QueryRow(
		`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != "14" {
		t.Fatalf("schema_version=%q, want 14", version)
	}
	if _, err := reopened.ListTasks(""); err != nil {
		t.Fatalf("tasks after migration: %v", err)
	}
	if _, err := reopened.ListTraces(0, 10); err != nil {
		t.Fatalf("traces after migration: %v", err)
	}
	if _, err := reopened.ListProjects(""); err != nil {
		t.Fatalf("projects after migration: %v", err)
	}
	if aliases, err := reopened.ListAliases(); err != nil || len(aliases) != 0 {
		t.Fatalf("aliases after migration: %d err=%v", len(aliases), err)
	}
	if members, err := reopened.ListMembers(); err != nil || len(members) != 3 {
		t.Fatalf("members after migration: %d err=%v", len(members), err)
	}
}
