package maestro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"muse-maestro-bridge/internal/mailbox"
	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
)

var t0 = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

func issueInviteApproved(t *testing.T, st *store.Store, member string, role protocol.Role, ttl time.Duration, now time.Time) (protocol.IssuedInvite, error) {
	t.Helper()
	req, err := st.RequestInvite(member, role, ttl, "maestro", "test invite", now)
	if err != nil {
		return protocol.IssuedInvite{}, err
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", now); err != nil {
		return protocol.IssuedInvite{}, err
	}
	return st.IssueApprovedInvite(req.ID, "maestro", now)
}

// fakeMailbox mirrors prototype/mailbox/worker.js semantics: one-time
// invite join, bearer token, idempotent send by message ID, unacked
// inbox, idempotent ack.
type fakeMailbox struct {
	mu       sync.Mutex
	invites  map[string]string // invite -> member
	tokens   map[string]string // token -> member
	messages map[string]*fakeMessage
	order    []string
	failSend bool
}

type fakeMessage struct {
	ID, Sender, Recipient, Body string
	Acked                       bool
}

func newFakeMailbox() *fakeMailbox {
	return &fakeMailbox{
		invites:  make(map[string]string),
		tokens:   make(map[string]string),
		messages: make(map[string]*fakeMessage),
	}
}

func (f *fakeMailbox) seedInvite(member, invite string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.invites[invite] = member
}

func (f *fakeMailbox) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/join", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Member, Invite string }
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if member, ok := f.invites[body.Invite]; !ok || member != body.Member {
			w.WriteHeader(401)
			json.NewEncoder(w).Encode(map[string]string{"error": "invite_invalid_used_or_expired"})
			return
		}
		delete(f.invites, body.Invite)
		token := "token-" + body.Member
		f.tokens[token] = body.Member
		json.NewEncoder(w).Encode(map[string]string{"member": body.Member, "token": token})
	})
	auth := func(r *http.Request) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	}
	mux.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		sender := auth(r)
		if sender == "" {
			w.WriteHeader(401)
			return
		}
		var body struct{ ID, To, Body string }
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failSend {
			w.WriteHeader(503)
			json.NewEncoder(w).Encode(map[string]string{"error": "unavailable"})
			return
		}
		if len(body.Body) > 65536 {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "bad_message_shape"})
			return
		}
		if existing, ok := f.messages[body.ID]; ok {
			if existing.Sender == sender && existing.Recipient == body.To && existing.Body == body.Body {
				json.NewEncoder(w).Encode(map[string]any{"id": body.ID, "queued": true, "duplicate": true})
				return
			}
			w.WriteHeader(409)
			json.NewEncoder(w).Encode(map[string]string{"error": "id_conflict"})
			return
		}
		f.messages[body.ID] = &fakeMessage{ID: body.ID, Sender: sender, Recipient: body.To, Body: body.Body}
		f.order = append(f.order, body.ID)
		json.NewEncoder(w).Encode(map[string]any{"id": body.ID, "queued": true})
	})
	mux.HandleFunc("/inbox", func(w http.ResponseWriter, r *http.Request) {
		member := auth(r)
		if member == "" {
			w.WriteHeader(401)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		type msg struct {
			ID        string `json:"id"`
			Sender    string `json:"sender"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
		}
		out := []msg{}
		for _, id := range f.order {
			m := f.messages[id]
			if m.Recipient == member && !m.Acked {
				out = append(out, msg{m.ID, m.Sender, m.Body, t0.Format(time.RFC3339)})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"member": member, "messages": out})
	})
	mux.HandleFunc("/ack", func(w http.ResponseWriter, r *http.Request) {
		member := auth(r)
		if member == "" {
			w.WriteHeader(401)
			return
		}
		var body struct{ ID string }
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		m, ok := f.messages[body.ID]
		if !ok || m.Recipient != member {
			w.WriteHeader(404)
			return
		}
		m.Acked = true
		json.NewEncoder(w).Encode(map[string]any{"id": body.ID, "acked": true})
	})
	return mux
}

func (f *fakeMailbox) inboxCount(member string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.messages {
		if m.Recipient == member && !m.Acked {
			n++
		}
	}
	return n
}

type fixture struct {
	st       *store.Store
	svc      *Service
	mailbox  *fakeMailbox
	server   *httptest.Server
	maestro  *protocol.Identity
	worker   *protocol.Identity
	reviewer *protocol.Identity
	tokens   map[string]string
	now      time.Time
}

func mustIdentity(t *testing.T, name string, role protocol.Role) *protocol.Identity {
	t.Helper()
	id, err := protocol.GenerateIdentity(name, role)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// newFixture: store with maestro registered+confirmed, fake mailbox
// with maestro joined, service wired with a controllable clock.
func newFixture(t *testing.T, cfg Config) *fixture {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "maestro.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{
		st: st, mailbox: newFakeMailbox(), now: t0,
		tokens: make(map[string]string),
	}
	f.maestro = mustIdentity(t, "maestro", protocol.RoleMaestro)
	f.worker = mustIdentity(t, "worker-a", protocol.RoleWorker)
	f.reviewer = mustIdentity(t, "reviewer-a", protocol.RoleReviewer)
	if _, err := st.RegisterMember(f.maestro.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmFingerprint("maestro", f.maestro.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}
	f.server = httptest.NewServer(f.mailbox.handler())
	t.Cleanup(f.server.Close)
	f.joinMailbox(t, "maestro")
	client := &MailboxClient{BaseURL: f.server.URL, Member: "maestro", Token: f.tokens["maestro"]}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return f.now }
	}
	svc, err := NewService(st, f.maestro, client, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc
	return f
}

func (f *fixture) joinMailbox(t *testing.T, member string) {
	t.Helper()
	invite := "mailbox-invite-" + member
	f.mailbox.seedInvite(member, invite)
	token, err := JoinMailbox(context.Background(), f.server.URL, member, invite, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.tokens[member] = token
}

func (f *fixture) clientFor(member string) *MailboxClient {
	return &MailboxClient{BaseURL: f.server.URL, Member: member, Token: f.tokens[member]}
}

// sendViaMailbox delivers an envelope to the maestro's mailbox inbox
// the way a member client (Task 4) will: namespaced message ID,
// encoded envelope as body, addressed to the maestro for routing
// (the envelope itself names the final recipient).
func (f *fixture) sendViaMailbox(t *testing.T, env protocol.Envelope) {
	t.Helper()
	wire, err := protocol.Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.clientFor(env.From).Send(context.Background(),
		env.From+"."+env.ID, "maestro", string(wire))
	if err != nil {
		t.Fatal(err)
	}
}

// registerDirect adds worker+reviewer to the roster confirmed, and
// joins them to the mailbox.
func (f *fixture) registerDirect(t *testing.T) {
	t.Helper()
	for _, id := range []*protocol.Identity{f.worker, f.reviewer} {
		if _, err := f.st.RegisterMember(id.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); err != nil {
			t.Fatal(err)
		}
		if err := f.st.ConfirmFingerprint(id.Member(), id.Fingerprint(), "owner", t0); err != nil {
			t.Fatal(err)
		}
		f.joinMailbox(t, id.Member())
	}
}

func sealedEnv(t *testing.T, from *protocol.Identity, to protocol.PublicIdentity,
	id string, typ protocol.MessageType, task string, payload []byte, at time.Time) protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: id, IdempotencyKey: id, From: from.Member(), To: to.Member,
		Type: typ, TaskID: task, Scope: protocol.ScopePairwise,
		Payload: payload, SentAt: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Seal(from, to); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestJoinViaMailboxPollPendingConfirmation(t *testing.T) {
	f := newFixture(t, Config{})
	issued, err := issueInviteApproved(t, f.st, "worker-a", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	f.joinMailbox(t, "worker-a")
	joinEnv, err := protocol.NewJoinEnvelope(f.worker, f.maestro.Public(),
		issued.Secret, "skill-1", []string{"go"}, "join-1", "join-1", t0)
	if err != nil {
		t.Fatal(err)
	}
	f.sendViaMailbox(t, joinEnv)
	res, err := f.svc.PollMailbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Joined != 1 || res.Rejected != 0 {
		t.Fatalf("poll: %+v", res)
	}
	member, ok, err := f.st.GetMember("worker-a")
	if err != nil || !ok {
		t.Fatalf("member: ok=%v err=%v", ok, err)
	}
	if member.Confirmed {
		t.Fatal("joined member confirmed without owner fingerprint check")
	}
	if member.SkillVersion != "skill-1" || len(member.Capabilities) != 1 {
		t.Fatalf("announce data lost: %+v", member)
	}
	// Invite reuse is rejected and acked away (no poison loop).
	join2, err := protocol.NewJoinEnvelope(f.worker, f.maestro.Public(),
		issued.Secret, "skill-1", nil, "join-2", "join-2", t0)
	if err != nil {
		t.Fatal(err)
	}
	f.sendViaMailbox(t, join2)
	res, err = f.svc.PollMailbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Rejected != 1 || f.mailbox.inboxCount("maestro") != 0 {
		t.Fatalf("reuse poll: %+v inbox=%d", res, f.mailbox.inboxCount("maestro"))
	}
	// Owner confirms the fingerprint read from the worker's chat.
	if err := f.st.ConfirmFingerprint("worker-a", f.worker.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}
	member, _, _ = f.st.GetMember("worker-a")
	if !member.Confirmed {
		t.Fatal("confirmation not recorded")
	}
}

func TestJoinClaimMismatchDoesNotBurnInvite(t *testing.T) {
	f := newFixture(t, Config{})
	issued, err := issueInviteApproved(t, f.st, "worker-a", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	// A different member presents worker-a's invite: rejected, and
	// the invite survives for the real worker-a.
	joinEnv, err := protocol.NewJoinEnvelope(f.reviewer, f.maestro.Public(),
		issued.Secret, "", nil, "join-x", "join-x", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Join(joinEnv); err == nil {
		t.Fatal("claim mismatch join accepted")
	}
	good, err := protocol.NewJoinEnvelope(f.worker, f.maestro.Public(),
		issued.Secret, "", nil, "join-1", "join-1", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Join(good); err != nil {
		t.Fatalf("invite burned by mismatch attempt: %v", err)
	}
}

func TestRoutingForwardAckAndRedelivery(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	// Worker sends a result addressed to the reviewer via maestro.
	env := sealedEnv(t, f.worker, f.reviewer.Public(), "r-1",
		protocol.MessageEscalate, "task-1", []byte(`{"result":"done"}`), t0)
	f.sendViaMailbox(t, env)
	res, err := f.svc.PollMailbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Routed != 1 || res.Forwarded != 1 {
		t.Fatalf("poll: %+v", res)
	}
	if got := f.mailbox.inboxCount("reviewer-a"); got != 1 {
		t.Fatalf("reviewer mailbox inbox=%d want 1", got)
	}
	// The forwarded body is the original signed envelope.
	msgs, err := f.clientFor("reviewer-a").Inbox(context.Background())
	if err != nil || len(msgs) != 1 {
		t.Fatalf("reviewer inbox: %v %v", msgs, err)
	}
	if msgs[0].Sender != "maestro" {
		t.Fatalf("relay sender=%s want maestro", msgs[0].Sender)
	}
	forwarded, err := protocol.Decode([]byte(msgs[0].Body))
	if err != nil || forwarded.From != "worker-a" {
		t.Fatalf("forwarded envelope: %+v %v", forwarded, err)
	}
	// Reviewer reconnects (announce) before acking: maestro
	// redelivers; mailbox dedup keeps exactly one copy.
	announce, err := protocol.NewAnnounceEnvelope(f.reviewer, "maestro",
		"ann-1", "ann-1", "skill-1", nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	f.sendViaMailbox(t, announce)
	if _, err := f.svc.PollMailbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.mailbox.inboxCount("reviewer-a"); got != 1 {
		t.Fatalf("redelivery duplicated mailbox mail: %d", got)
	}
	pending, _ := f.st.PendingFor("reviewer-a", 10)
	if len(pending) != 1 || pending[0].Attempts < 2 {
		t.Fatalf("pending after redelivery: %+v", pending)
	}
	// Reviewer acks via heartbeat; queue drains.
	hb, err := protocol.NewHeartbeatEnvelope(f.reviewer, f.maestro.Public(),
		protocol.HeartbeatPayload{SkillVersion: "skill-1", AckedIDs: []string{"r-1"}},
		"hb-1", "hb-1", t0)
	if err != nil {
		t.Fatal(err)
	}
	f.sendViaMailbox(t, hb)
	if _, err := f.svc.PollMailbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	pending, _ = f.st.PendingFor("reviewer-a", 10)
	if len(pending) != 0 {
		t.Fatalf("acked mail still pending: %+v", pending)
	}
}

func TestPollRejectsPoisonForeignAndMismatch(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	// Undecodable body from a joined member.
	if _, err := f.clientFor("worker-a").Send(ctx, "worker-a.junk", "maestro", "not json"); err != nil {
		t.Fatal(err)
	}
	// Sender mismatch: worker's mailbox token carries an envelope
	// claiming to be from the reviewer.
	env := sealedEnv(t, f.reviewer, f.maestro.Public(), "mm-1",
		protocol.MessageTaskResult, "task-1", []byte("x"), t0)
	wire, _ := protocol.Encode(env)
	if _, err := f.clientFor("worker-a").Send(ctx, "worker-a.mm-1", "maestro", string(wire)); err != nil {
		t.Fatal(err)
	}
	// Foreign identity, correctly signed, not on the roster. It
	// joins the mailbox (mailbox invites are seeded separately) but
	// the maestro roster refuses it.
	outsider := mustIdentity(t, "outsider", protocol.RoleWorker)
	f.joinMailbox(t, "outsider")
	foreign := sealedEnv(t, outsider, f.maestro.Public(), "f-1",
		protocol.MessageTaskResult, "task-1", []byte("x"), t0)
	f.sendViaMailbox(t, foreign)

	res, err := f.svc.PollMailbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rejected != 3 {
		t.Fatalf("poll: %+v want 3 rejected", res)
	}
	if got := f.mailbox.inboxCount("maestro"); got != 0 {
		t.Fatalf("poison mail left in inbox: %d", got)
	}
	if pending, _ := f.st.PendingFor("maestro", 10); len(pending) != 0 {
		t.Fatalf("rejected mail queued: %+v", pending)
	}
	entries, _ := f.st.AuditEntries(0, 100)
	rejected := 0
	for _, e := range entries {
		if e.Kind == "message.rejected" {
			rejected++
		}
	}
	if rejected < 3 {
		t.Fatalf("audited rejections=%d want >=3", rejected)
	}
}

func TestDuplicateDeliveryNoDoubleQueue(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	env := sealedEnv(t, f.worker, f.reviewer.Public(), "r-1",
		protocol.MessageEscalate, "task-1", []byte("x"), t0)
	f.sendViaMailbox(t, env)
	// Same envelope again under a different mailbox message ID
	// (member retry after a lost ack).
	wire, _ := protocol.Encode(env)
	if _, err := f.clientFor("worker-a").Send(context.Background(),
		"worker-a.r-1-retry", "maestro", string(wire)); err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.PollMailbox(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Duplicates != 1 {
		t.Fatalf("poll: %+v want 1 duplicate", res)
	}
	if pending, _ := f.st.PendingFor("reviewer-a", 10); len(pending) != 1 {
		t.Fatalf("pending=%d want 1", len(pending))
	}
	if got := f.mailbox.inboxCount("reviewer-a"); got != 1 {
		t.Fatalf("reviewer mailbox=%d want 1", got)
	}
}

func TestForwardFailureStaysQueuedThenSucceeds(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	f.mailbox.mu.Lock()
	f.mailbox.failSend = true
	f.mailbox.mu.Unlock()
	env, _, err := f.svc.SendAsMaestro(context.Background(), "worker-a",
		protocol.MessageEscalate, "task-1", protocol.ScopePairwise, "", []byte(`{"kind":"notice","detail":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	pending, _ := f.st.PendingFor("worker-a", 10)
	if len(pending) != 1 || pending[0].Status != store.QueueQueued {
		t.Fatalf("mail lost on forward failure: %+v", pending)
	}
	f.mailbox.mu.Lock()
	f.mailbox.failSend = false
	f.mailbox.mu.Unlock()
	forwarded, err := f.svc.ForwardPending(context.Background())
	if err != nil || forwarded != 1 {
		t.Fatalf("forward retry: %d %v", forwarded, err)
	}
	msgs, err := f.clientFor("worker-a").Inbox(context.Background())
	if err != nil || len(msgs) != 1 {
		t.Fatalf("worker inbox: %v %v", msgs, err)
	}
	got, err := protocol.Decode([]byte(msgs[0].Body))
	if err != nil || got.ID != env.ID || got.From != "maestro" {
		t.Fatalf("delivered envelope: %+v %v", got, err)
	}
	plain, err := got.OpenPayload(f.worker)
	if err != nil || string(plain) != `{"kind":"notice","detail":"x"}` {
		t.Fatalf("payload: %s %v", plain, err)
	}
}

func TestSendAsMaestroIdempotencyKeyResendNoSecondCopy(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	payload := []byte(`{"kind":"notice","detail":"x"}`)
	env, duplicate, err := f.svc.SendAsMaestro(ctx, "worker-a",
		protocol.MessageEscalate, "task-1", protocol.ScopePairwise,
		"assign-task-1", payload)
	if err != nil || duplicate {
		t.Fatalf("first send: duplicate=%v err=%v", duplicate, err)
	}
	if env.IdempotencyKey != "assign-task-1" {
		t.Fatalf("envelope key = %q, want caller key", env.IdempotencyKey)
	}
	if pending, _ := f.st.PendingFor("worker-a", 10); len(pending) != 1 {
		t.Fatalf("pending after first send = %d, want 1", len(pending))
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("worker inbox after first send = %d, want 1", got)
	}

	// Retry after doubt about delivery, an hour later: same key and
	// content must return the original envelope and queue/relay no
	// second copy, even though a re-seal would differ on the wire.
	f.now = t0.Add(time.Hour)
	again, duplicate, err := f.svc.SendAsMaestro(ctx, "worker-a",
		protocol.MessageEscalate, "task-1", protocol.ScopePairwise,
		"assign-task-1", payload)
	if err != nil || !duplicate {
		t.Fatalf("resend: duplicate=%v err=%v", duplicate, err)
	}
	if again.ID != env.ID {
		t.Fatalf("resend envelope ID = %q, want original %q", again.ID, env.ID)
	}
	if pending, _ := f.st.PendingFor("worker-a", 10); len(pending) != 1 {
		t.Fatalf("pending after resend = %d, want 1 (no second copy)", len(pending))
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("worker inbox after resend = %d, want 1 (no second copy)", got)
	}

	// Same key, different content is a conflict, never a silent
	// duplicate and never a second copy.
	if _, _, err := f.svc.SendAsMaestro(ctx, "worker-a",
		protocol.MessageEscalate, "task-1", protocol.ScopePairwise,
		"assign-task-1", []byte(`{"kind":"notice","detail":"y"}`)); !errors.Is(err, protocol.ErrIdempotencyConflict) {
		t.Fatalf("same key different payload: err=%v, want idempotency conflict", err)
	}
	if _, _, err := f.svc.SendAsMaestro(ctx, "reviewer-a",
		protocol.MessageEscalate, "task-1", protocol.ScopePairwise,
		"assign-task-1", payload); !errors.Is(err, protocol.ErrIdempotencyConflict) {
		t.Fatalf("same key different recipient: err=%v, want idempotency conflict", err)
	}
	if pending, _ := f.st.PendingFor("worker-a", 10); len(pending) != 1 {
		t.Fatalf("pending after conflicts = %d, want 1", len(pending))
	}
	if pending, _ := f.st.PendingFor("reviewer-a", 10); len(pending) != 0 {
		t.Fatalf("reviewer pending after conflict = %d, want 0", len(pending))
	}

	// The absorbed retry is audited exactly once as a duplicate.
	entries, err := f.st.AuditEntries(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	duplicates := 0
	for _, e := range entries {
		if e.Kind == "message.duplicate" {
			duplicates++
		}
	}
	if duplicates != 1 {
		t.Fatalf("message.duplicate audited %d times, want 1", duplicates)
	}
}

func TestOversizeEnvelopeFailsTerminallyWithAlert(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	big := make([]byte, 70_000)
	for i := range big {
		big[i] = 'x'
	}
	if _, _, err := f.svc.SendAsMaestro(context.Background(), "worker-a",
		protocol.MessageEscalate, "", protocol.ScopePairwise, "", big); err != nil {
		t.Fatal(err)
	}
	pending, _ := f.st.PendingFor("worker-a", 10)
	if len(pending) != 1 || pending[0].Status != store.QueueFailed || pending[0].LastError == "" {
		t.Fatalf("oversize mail not terminally failed and visible: %+v", pending)
	}
	alerts, err := f.st.ListAlerts(true)
	if err != nil || len(alerts) == 0 {
		t.Fatalf("no alert for stuck oversize mail: %v %v", alerts, err)
	}
	// Terminal: later forwarding passes neither retry it, nor count
	// it as forwarded, nor audit it again; the alert stays open.
	forwarded, err := f.svc.ForwardPending(context.Background())
	if err != nil || forwarded != 0 {
		t.Fatalf("forward pass after terminal failure: forwarded=%d err=%v", forwarded, err)
	}
	pending, _ = f.st.PendingFor("worker-a", 10)
	if len(pending) != 1 || pending[0].Attempts != 1 {
		t.Fatalf("terminal failure retried: %+v", pending)
	}
	entries, err := f.st.AuditEntries(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	failures := 0
	for _, e := range entries {
		if e.Kind == "message.forward_failed" {
			failures++
		}
	}
	if failures != 1 {
		t.Fatalf("forward_failed audited %d times, want exactly 1", failures)
	}
	if alerts, err = f.st.ListAlerts(true); err != nil || len(alerts) == 0 {
		t.Fatalf("forward_failed alert did not remain open: %v %v", alerts, err)
	}
	// And it does not block later mail to the same member.
	if _, _, err := f.svc.SendAsMaestro(context.Background(), "worker-a",
		protocol.MessageEscalate, "", protocol.ScopePairwise, "", []byte(`{"kind":"notice","detail":"later mail"}`)); err != nil {
		t.Fatal(err)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != 1 {
		t.Fatalf("later mail blocked by terminal failure: worker inbox=%d want 1", got)
	}
}

func TestAlertsAbsenceQueueDepthAndAnchor(t *testing.T) {
	var notified []store.Alert
	cfg := Config{
		AbsenceThreshold:    10 * time.Minute,
		QueueDepthThreshold: 2,
		AnchorInterval:      time.Hour,
	}
	f := newFixture(t, cfg)
	f.svc.sink = AlertSinkFunc(func(_ context.Context, a store.Alert) error {
		notified = append(notified, a)
		return nil
	})
	f.registerDirect(t)
	// Worker seen long ago with 3 queued; reviewer fresh.
	if err := f.st.TouchMember("worker-a", protocol.CurrentSkillVersion, nil, t0.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := f.st.TouchMember("reviewer-a", protocol.CurrentSkillVersion, nil, t0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		env := sealedEnv(t, f.maestro, f.worker.Public(), fmt.Sprintf("m-%d", i),
			protocol.MessageTaskAssign, "task-1", []byte("x"), t0)
		wire, _ := protocol.Encode(env)
		if _, err := f.st.AcceptEnvelope(env, wire, true, true, t0); err != nil {
			t.Fatal(err)
		}
	}
	raised, err := f.svc.CheckAlerts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, a := range raised {
		kinds[a.Kind+":"+a.Member] = true
	}
	if !kinds["member_absent:worker-a"] || !kinds["queue_depth:worker-a"] || !kinds["anchor_due:"] {
		t.Fatalf("raised: %+v", raised)
	}
	if len(notified) != len(raised) {
		t.Fatalf("sink notified %d of %d", len(notified), len(raised))
	}
	// Anchor detail carries the chain head for the owner chat.
	for _, a := range raised {
		if a.Kind == "anchor_due" && !strings.Contains(a.Detail, `"seq"`) {
			t.Fatalf("anchor alert detail lacks anchor: %s", a.Detail)
		}
	}
	// Second check inside the renotify window raises nothing new.
	raised, err = f.svc.CheckAlerts(context.Background())
	if err != nil || len(raised) != 0 {
		t.Fatalf("re-alert spam: %+v %v", raised, err)
	}
	// Worker returns and queue drains: alerts clear.
	if err := f.st.TouchMember("worker-a", protocol.CurrentSkillVersion, nil, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AckQueue("worker-a", []string{"m-0", "m-1", "m-2"}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AnchorNow("owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CheckAlerts(context.Background()); err != nil {
		t.Fatal(err)
	}
	open, err := f.st.ListAlerts(true)
	if err != nil || len(open) != 0 {
		t.Fatalf("alerts not cleared: %+v %v", open, err)
	}
}

func TestBackupNowPrunesToKeep(t *testing.T) {
	dir := t.TempDir()
	f := newFixture(t, Config{BackupDir: dir, BackupKeep: 2})
	f.registerDirect(t)
	for i := 0; i < 3; i++ {
		f.now = t0.Add(time.Duration(i) * time.Hour)
		if _, err := f.svc.BackupNow(); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	dbs := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".db") {
			dbs++
		}
	}
	if dbs != 2 {
		t.Fatalf("backups kept=%d want 2 (%v)", dbs, entries)
	}
}

func TestRunLoopPollsAndStopsOnCancel(t *testing.T) {
	f := newFixture(t, Config{PollInterval: 20 * time.Millisecond, AlertInterval: time.Hour})
	issued, err := issueInviteApproved(t, f.st, "worker-a", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	f.joinMailbox(t, "worker-a")
	joinEnv, err := protocol.NewJoinEnvelope(f.worker, f.maestro.Public(),
		issued.Secret, "skill-1", nil, "join-1", "join-1", t0)
	if err != nil {
		t.Fatal(err)
	}
	f.sendViaMailbox(t, joinEnv)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.svc.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok, _ := f.st.GetMember("worker-a"); ok {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("run loop did not process the join")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run loop did not stop on cancel")
	}
}

func TestMailboxClientErrorsAndHTTPSRule(t *testing.T) {
	f := newFixture(t, Config{})
	ctx := context.Background()
	if _, err := JoinMailbox(ctx, f.server.URL, "worker-a", "wrong-invite", nil); !errors.Is(err, ErrMailboxAuth) {
		t.Fatalf("bad invite join: %v", err)
	}
	bad := &MailboxClient{BaseURL: f.server.URL, Member: "maestro", Token: "wrong-token-value"}
	if _, err := bad.Inbox(ctx); !errors.Is(err, ErrMailboxAuth) {
		t.Fatalf("bad token inbox: %v", err)
	} else if strings.Contains(err.Error(), "wrong-token-value") {
		t.Fatal("token leaked into error")
	}
	// Plain HTTP to a non-loopback host is refused before any send.
	remote := &MailboxClient{BaseURL: "http://example.com", Member: "maestro", Token: "x"}
	if err := remote.Health(ctx); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("http remote accepted: %v", err)
	}
	// Duplicate vs conflict at the mailbox layer.
	f.joinMailbox(t, "worker-a")
	client := f.clientFor("worker-a")
	dup, err := client.Send(ctx, "worker-a.m-1", "maestro", "body")
	if err != nil || dup {
		t.Fatalf("first send: dup=%v err=%v", dup, err)
	}
	dup, err = client.Send(ctx, "worker-a.m-1", "maestro", "body")
	if err != nil || !dup {
		t.Fatalf("duplicate send: dup=%v err=%v", dup, err)
	}
	if _, err := client.Send(ctx, "worker-a.m-1", "maestro", "other"); !errors.Is(err, ErrMailboxConflict) {
		t.Fatalf("conflict send: %v", err)
	}
	if _, err := client.Send(ctx, "worker-a.big", "maestro", strings.Repeat("x", 65537)); !errors.Is(err, ErrMailboxTooLarge) {
		t.Fatalf("oversize send: %v", err)
	}
}

func TestInviteCannotGrantMaestroAndAnnounceMustAddressMaestro(t *testing.T) {
	f := newFixture(t, Config{})
	if _, err := issueInviteApproved(t, f.st, "sneaky", protocol.RoleMaestro, time.Hour, t0); err == nil {
		t.Fatal("invite granting maestro role issued")
	}
	f.registerDirect(t)
	announce, err := protocol.NewAnnounceEnvelope(f.worker, "reviewer-a",
		"ann-x", "ann-x", "skill-1", nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Submit(context.Background(), announce); err == nil {
		t.Fatal("announce addressed to a non-maestro accepted")
	}
	if _, _, err := f.svc.SendAsMaestro(context.Background(), "worker-a",
		protocol.MessageHeartbeat, "", protocol.ScopePrivate, "", nil); err == nil {
		t.Fatal("maestro-originated heartbeat accepted")
	}
}

func TestForwardingMailboxHostileEnvelopeIDs(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	// Valid envelope IDs that cannot appear verbatim in a mailbox
	// message ID: a colon, and the maximum 128-byte length. The
	// member's transport IDs are ordinary; the envelope IDs inside
	// are what forwarding must survive.
	hostile := []string{"task:1", strings.Repeat("x", 128), "normal-1"}
	for i, id := range hostile {
		env := sealedEnv(t, f.worker, f.reviewer.Public(), id,
			protocol.MessageEscalate, "task-1", []byte("x"), t0)
		wire, err := protocol.Encode(env)
		if err != nil {
			t.Fatal(err)
		}
		transportID := fmt.Sprintf("worker-a.transport-%d", i)
		if _, err := f.clientFor("worker-a").Send(ctx, transportID, "maestro", string(wire)); err != nil {
			t.Fatal(err)
		}
	}
	res, err := f.svc.PollMailbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Routed != 3 || res.Forwarded != 3 {
		t.Fatalf("poll: %+v want 3 routed and 3 forwarded (hostile IDs must not poison forwarding)", res)
	}
	msgs, err := f.clientFor("reviewer-a").Inbox(ctx)
	if err != nil || len(msgs) != 3 {
		t.Fatalf("reviewer inbox: %d %v", len(msgs), err)
	}
	seen := map[string]bool{}
	for _, msg := range msgs {
		if !mailbox.ValidMessageID(msg.ID) {
			t.Fatalf("forwarded mailbox id %q does not fit the mailbox shape", msg.ID)
		}
		if seen[msg.ID] {
			t.Fatalf("forwarded mailbox id %q reused for two envelopes", msg.ID)
		}
		seen[msg.ID] = true
	}
	// Redelivery on announce re-offers under the same mailbox IDs,
	// so the relay dedups instead of duplicating.
	announce, err := protocol.NewAnnounceEnvelope(f.reviewer, "maestro",
		"ann-1", "ann-1", "skill-1", nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	f.sendViaMailbox(t, announce)
	if _, err := f.svc.PollMailbox(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.mailbox.inboxCount("reviewer-a"); got != 3 {
		t.Fatalf("redelivery duplicated mailbox mail: %d want 3", got)
	}
	// A mailbox shape failure is permanent, never transient.
	if _, err := f.clientFor("worker-a").Send(ctx, "task:1", "maestro", "body"); !errors.Is(err, ErrMailboxInvalidShape) {
		t.Fatalf("invalid mailbox id send: %v want ErrMailboxInvalidShape", err)
	}
	if _, err := f.clientFor("worker-a").Send(ctx, "worker-a.m-1", "Worker_A", "body"); !errors.Is(err, ErrMailboxInvalidShape) {
		t.Fatalf("invalid mailbox recipient send: %v want ErrMailboxInvalidShape", err)
	}
}

func TestHeartbeatAck500DoesNotBlockPoll(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ids := make([]string, 0, 500)
	for i := 0; i < 500; i++ {
		id := fmt.Sprintf("ack-%03d-%s", i, strings.Repeat("y", 24))
		ids = append(ids, id)
		env := sealedEnv(t, f.maestro, f.reviewer.Public(), id,
			protocol.MessageTaskAssign, "task-1", []byte("x"), t0)
		wire, err := protocol.Encode(env)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.AcceptEnvelope(env, wire, true, true, t0); err != nil {
			t.Fatal(err)
		}
	}
	hb, err := protocol.NewHeartbeatEnvelope(f.reviewer, f.maestro.Public(),
		protocol.HeartbeatPayload{SkillVersion: "skill-1", AckedIDs: ids},
		"hb-500", "hb-500", t0)
	if err != nil {
		t.Fatal(err)
	}
	f.sendViaMailbox(t, hb)
	if _, err := f.svc.PollMailbox(context.Background()); err != nil {
		t.Fatalf("500-ack heartbeat blocked the poll: %v", err)
	}
	if got := f.mailbox.inboxCount("maestro"); got != 0 {
		t.Fatalf("heartbeat left unacked in mailbox: %d", got)
	}
	if pending, _ := f.st.PendingFor("reviewer-a", 1000); len(pending) != 0 {
		t.Fatalf("500 acked envelopes still pending: %d", len(pending))
	}
	entries, err := f.st.AuditEntries(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Kind != "queue.acked" {
			continue
		}
		found = true
		if len(e.Detail) > 4096 {
			t.Fatalf("queue.acked detail %d bytes exceeds the 4096 audit cap", len(e.Detail))
		}
		if !strings.Contains(e.Detail, `"count":500`) || !strings.Contains(e.Detail, `"ids_sha256"`) {
			t.Fatalf("queue.acked detail lacks count/hash summary: %s", e.Detail)
		}
	}
	if !found {
		t.Fatal("no queue.acked audit entry for the 500 acks")
	}
	if err := f.st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}
