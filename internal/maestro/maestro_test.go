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

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
)

var t0 = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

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
	if _, err := st.RegisterMember(f.maestro.Public(), "skill-1", nil, "owner", t0); err != nil {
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
		if _, err := f.st.RegisterMember(id.Public(), "skill-1", nil, "owner", t0); err != nil {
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
	issued, err := f.st.IssueInvite("worker-a", protocol.RoleWorker, time.Hour, t0)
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
	issued, err := f.st.IssueInvite("worker-a", protocol.RoleWorker, time.Hour, t0)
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
		protocol.MessageReviewRequest, "task-1", []byte(`{"result":"done"}`), t0)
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
		protocol.MessageReviewRequest, "task-1", []byte("x"), t0)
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
	env, err := f.svc.SendAsMaestro(context.Background(), "worker-a",
		protocol.MessageTaskAssign, "task-1", protocol.ScopePairwise, []byte(`{"work":"x"}`))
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
	if err != nil || string(plain) != `{"work":"x"}` {
		t.Fatalf("payload: %s %v", plain, err)
	}
}

func TestOversizeEnvelopeStaysQueuedWithAlert(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	big := make([]byte, 70_000)
	for i := range big {
		big[i] = 'x'
	}
	if _, err := f.svc.SendAsMaestro(context.Background(), "worker-a",
		protocol.MessageTaskAssign, "task-1", protocol.ScopePairwise, big); err != nil {
		t.Fatal(err)
	}
	pending, _ := f.st.PendingFor("worker-a", 10)
	if len(pending) != 1 || pending[0].Status != store.QueueQueued || pending[0].LastError == "" {
		t.Fatalf("oversize mail not visibly stuck: %+v", pending)
	}
	alerts, err := f.st.ListAlerts(true)
	if err != nil || len(alerts) == 0 {
		t.Fatalf("no alert for stuck oversize mail: %v %v", alerts, err)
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
	if err := f.st.TouchMember("worker-a", "skill-1", nil, t0.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := f.st.TouchMember("reviewer-a", "skill-1", nil, t0); err != nil {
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
	if err := f.st.TouchMember("worker-a", "skill-1", nil, t0); err != nil {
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
	issued, err := f.st.IssueInvite("worker-a", protocol.RoleWorker, time.Hour, t0)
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
	if _, err := f.st.IssueInvite("sneaky", protocol.RoleMaestro, time.Hour, t0); err == nil {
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
	if _, err := f.svc.SendAsMaestro(context.Background(), "worker-a",
		protocol.MessageHeartbeat, "", protocol.ScopePrivate, nil); err == nil {
		t.Fatal("maestro-originated heartbeat accepted")
	}
}
