package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"wakilmesh/internal/client"
	"wakilmesh/internal/protocol"
)

var t0 = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

// fakeMailbox mirrors prototype/mailbox/worker.js semantics, with
// failure toggles for reconnect/ack-order tests.
type fakeMailbox struct {
	mu       sync.Mutex
	invites  map[string]string
	tokens   map[string]string
	messages map[string]*fakeMessage
	order    []string
	failAll  bool
	failSend bool
	failAck  bool
	seq      int
}

type fakeMessage struct {
	ID, Sender, Recipient, Body string
	Acked                       bool
}

func newFakeMailbox() *fakeMailbox {
	return &fakeMailbox{
		invites:  map[string]string{},
		tokens:   map[string]string{},
		messages: map[string]*fakeMessage{},
	}
}

func (f *fakeMailbox) seedInvite(member, invite string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.invites[invite] = member
}

func (f *fakeMailbox) setFail(all, send, ack bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failAll, f.failSend, f.failAck = all, send, ack
}

// insert plants a message as if the relay held it (e.g. maestro
// forwarded mail, or foreign mail outside the maestro route).
func (f *fakeMailbox) insert(id, sender, recipient, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.messages[id]; !ok {
		f.order = append(f.order, id)
	}
	f.messages[id] = &fakeMessage{ID: id, Sender: sender, Recipient: recipient, Body: body}
}

// redeliver makes an acked message unacked again (ack lost in flight).
func (f *fakeMailbox) redeliver(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.messages[id]; ok {
		m.Acked = false
	}
}

func (f *fakeMailbox) inboxFor(recipient string) []fakeMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeMessage
	for _, id := range f.order {
		m := f.messages[id]
		if m.Recipient == recipient && !m.Acked {
			out = append(out, *m)
		}
	}
	return out
}

func (f *fakeMailbox) allFor(recipient string) []fakeMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeMessage
	for _, id := range f.order {
		m := f.messages[id]
		if m.Recipient == recipient {
			out = append(out, *m)
		}
	}
	return out
}

// envelopesFor decodes every relay message addressed to recipient.
func (f *fakeMailbox) envelopesFor(t *testing.T, recipient string) []protocol.Envelope {
	t.Helper()
	var out []protocol.Envelope
	for _, m := range f.allFor(recipient) {
		env, err := protocol.Decode([]byte(m.Body))
		if err != nil {
			t.Fatalf("relay body for %s undecodable: %v", recipient, err)
		}
		out = append(out, env)
	}
	return out
}

func (f *fakeMailbox) handler() http.Handler {
	mux := http.NewServeMux()
	down := func(w http.ResponseWriter) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failAll {
			w.WriteHeader(503)
			json.NewEncoder(w).Encode(map[string]string{"error": "unavailable"})
			return true
		}
		return false
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if down(w) {
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/join", func(w http.ResponseWriter, r *http.Request) {
		if down(w) {
			return
		}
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
		f.seq++
		token := fmt.Sprintf("token-%s-%d", body.Member, f.seq)
		f.tokens[token] = body.Member
		json.NewEncoder(w).Encode(map[string]string{"member": body.Member, "token": token})
	})
	auth := func(r *http.Request) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	}
	mux.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		if down(w) {
			return
		}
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
			return
		}
		if existing, ok := f.messages[body.ID]; ok {
			if existing.Sender == sender && existing.Recipient == body.To && existing.Body == body.Body {
				json.NewEncoder(w).Encode(map[string]any{"id": body.ID, "queued": true, "duplicate": true})
				return
			}
			w.WriteHeader(409)
			return
		}
		f.messages[body.ID] = &fakeMessage{ID: body.ID, Sender: sender, Recipient: body.To, Body: body.Body}
		f.order = append(f.order, body.ID)
		json.NewEncoder(w).Encode(map[string]any{"id": body.ID, "queued": true})
	})
	mux.HandleFunc("/inbox", func(w http.ResponseWriter, r *http.Request) {
		if down(w) {
			return
		}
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
			if m.Recipient == member && !m.Acked && len(out) < 100 {
				out = append(out, msg{m.ID, m.Sender, m.Body, t0.Format(time.RFC3339)})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"member": member, "messages": out})
	})
	mux.HandleFunc("/ack", func(w http.ResponseWriter, r *http.Request) {
		if down(w) {
			return
		}
		member := auth(r)
		if member == "" {
			w.WriteHeader(401)
			return
		}
		var body struct{ ID string }
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failAck {
			w.WriteHeader(503)
			json.NewEncoder(w).Encode(map[string]string{"error": "unavailable"})
			return
		}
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

type fixture struct {
	t       *testing.T
	dir     string
	mailbox *fakeMailbox
	server  *httptest.Server
	maestro *protocol.Identity
	now     time.Time
	client  *client.Client
}

func mustIdentity(t *testing.T, name string, role protocol.Role) *protocol.Identity {
	t.Helper()
	id, err := protocol.GenerateIdentity(name, role)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) initOptions() client.InitOptions {
	return client.InitOptions{
		DBPath:             filepath.Join(f.dir, "client.db"),
		IdentityPath:       filepath.Join(f.dir, "identity.json"),
		TokenPath:          filepath.Join(f.dir, "mailbox.token"),
		Member:             "worker-a",
		Role:               protocol.RoleWorker,
		SkillVersion:       "skill-1",
		Capabilities:       []string{"go", "research"},
		MailboxURL:         f.server.URL,
		Maestro:            f.maestro.Public(),
		MaestroFingerprint: f.maestro.Fingerprint(),
		Now:                func() time.Time { return f.now },
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func newFixture(t *testing.T, tweak func(*client.InitOptions)) *fixture {
	t.Helper()
	f := &fixture{t: t, dir: t.TempDir(), mailbox: newFakeMailbox(), now: t0}
	f.maestro = mustIdentity(t, "maestro", protocol.RoleMaestro)
	f.server = httptest.NewServer(f.mailbox.handler())
	t.Cleanup(f.server.Close)
	opts := f.initOptions()
	if tweak != nil {
		tweak(&opts)
	}
	c, err := client.Init(opts)
	if err != nil {
		t.Fatal(err)
	}
	f.client = c
	t.Cleanup(func() { c.Close() })
	return f
}

// join runs mailbox join + protocol join the way install will.
func (f *fixture) join() {
	f.t.Helper()
	f.mailbox.seedInvite("worker-a", "mailbox-invite-worker")
	if err := f.client.JoinMailbox(context.Background(), "mailbox-invite-worker"); err != nil {
		f.t.Fatal(err)
	}
	if err := f.client.Join(context.Background(), "protocol-invite-secret"); err != nil {
		f.t.Fatal(err)
	}
}

// deliverFromMaestro plants a sealed maestro envelope in the worker
// mailbox inbox, as maestro forwarding would (hashed relay ID).
func (f *fixture) deliverFromMaestro(id string, typ protocol.MessageType, task string, payload []byte) protocol.Envelope {
	f.t.Helper()
	workerPub := f.workerPublic()
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: id, IdempotencyKey: id, From: "maestro", To: "worker-a",
		Type: typ, TaskID: task, Scope: protocol.ScopePairwise,
		Payload: payload, SentAt: f.now,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := env.Seal(f.maestro, workerPub); err != nil {
		f.t.Fatal(err)
	}
	wire, err := protocol.Encode(env)
	if err != nil {
		f.t.Fatal(err)
	}
	relayID := "maestro." + strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return '-'
	}, id)
	f.mailbox.insert(relayID, "maestro", "worker-a", string(wire))
	return env
}

func (f *fixture) workerPublic() protocol.PublicIdentity {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, "identity.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	id, err := protocol.ImportIdentity(raw)
	if err != nil {
		f.t.Fatal(err)
	}
	return id.Public()
}

func (f *fixture) queueByID(id string) (client.Inbound, bool) {
	f.t.Helper()
	items, err := f.client.Queue(1000)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, item := range items {
		if item.EnvelopeID == id {
			return item, true
		}
	}
	return client.Inbound{}, false
}

func TestInitPinsMaestroAndRejectsMismatch(t *testing.T) {
	dir := t.TempDir()
	maestro := mustIdentity(t, "maestro", protocol.RoleMaestro)
	other := mustIdentity(t, "maestro", protocol.RoleMaestro)
	base := client.InitOptions{
		DBPath: filepath.Join(dir, "client.db"), IdentityPath: filepath.Join(dir, "identity.json"),
		TokenPath: filepath.Join(dir, "mailbox.token"), Member: "worker-a", Role: protocol.RoleWorker,
		SkillVersion: "skill-1", MailboxURL: "https://mailbox.example.invalid",
		Maestro: maestro.Public(), MaestroFingerprint: other.Fingerprint(),
	}
	if _, err := client.Init(base); err == nil {
		t.Fatal("init with mismatched pinned maestro fingerprint succeeded")
	}
	for _, path := range []string{base.DBPath, base.IdentityPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("failed init left %s behind", path)
		}
	}
	badRole := base
	badRole.MaestroFingerprint = maestro.Fingerprint()
	badRole.Role = protocol.RoleMaestro
	if _, err := client.Init(badRole); err == nil {
		t.Fatal("client init with maestro role succeeded")
	}
	good := base
	good.MaestroFingerprint = maestro.Fingerprint()
	c, err := client.Init(good)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.Member() != "worker-a" || c.Role() != protocol.RoleWorker || c.MaestroName() != "maestro" {
		t.Fatalf("identity: %s %s maestro=%s", c.Member(), c.Role(), c.MaestroName())
	}
	info, err := os.Stat(good.IdentityPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("identity file perm %v, want 0600", info.Mode().Perm())
	}
	status, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.Joined || status.Fingerprint != c.Fingerprint() || status.MaestroFingerprint != maestro.Fingerprint() {
		t.Fatalf("status: %+v", status)
	}
	if _, err := client.Init(good); !errors.Is(err, client.ErrAlreadyInitialized) {
		t.Fatalf("re-init: %v, want ErrAlreadyInitialized", err)
	}
}

func TestJoinAnnounceHeartbeat(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	// Announce/heartbeat/send before join answer with a clear note.
	if err := f.client.Announce(ctx); !errors.Is(err, client.ErrNotJoined) {
		t.Fatalf("announce before join: %v", err)
	}
	f.join()
	// Token file is 0600 and the mailbox invite is consumed.
	info, err := os.Stat(filepath.Join(f.dir, "mailbox.token"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v perm=%v", err, info.Mode().Perm())
	}
	if err := f.client.JoinMailbox(ctx, "mailbox-invite-worker"); err == nil {
		t.Fatal("second mailbox join succeeded")
	}
	if err := f.client.Join(ctx, "another-secret"); !errors.Is(err, client.ErrAlreadyJoined) {
		t.Fatalf("second protocol join: %v, want ErrAlreadyJoined", err)
	}
	// The join envelope reached the maestro mailbox sealed: the
	// invite secret never appears in the relay body.
	msgs := f.mailbox.allFor("maestro")
	if len(msgs) != 1 {
		t.Fatalf("maestro relay messages: %d", len(msgs))
	}
	if strings.Contains(msgs[0].Body, "protocol-invite-secret") {
		t.Fatal("invite secret travelled in plaintext")
	}
	joinEnv, err := protocol.Decode([]byte(msgs[0].Body))
	if err != nil {
		t.Fatal(err)
	}
	if !joinEnv.Encrypted || joinEnv.Type != protocol.MessageMemberAnnounce {
		t.Fatalf("join envelope: %+v", joinEnv)
	}
	payload, err := protocol.OpenJoin(joinEnv, f.maestro)
	if err != nil {
		t.Fatal(err)
	}
	if payload.InviteSecret != "protocol-invite-secret" || payload.SkillVersion != "skill-1" ||
		payload.Identity.Member != "worker-a" || payload.Identity.Role != protocol.RoleWorker ||
		len(payload.Capabilities) != 2 || payload.Fingerprint != f.client.Fingerprint() {
		t.Fatalf("join payload: %+v", payload)
	}
	// Relay ID is hashed and fits the mailbox shape.
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`).MatchString(msgs[0].ID) {
		t.Fatalf("relay id shape: %q", msgs[0].ID)
	}
	// Announce: identity/role/capabilities/skill, self-signed.
	if err := f.client.Announce(ctx); err != nil {
		t.Fatal(err)
	}
	envs := f.mailbox.envelopesFor(t, "maestro")
	announce, err := protocol.ParseAnnounce(envs[len(envs)-1])
	if err != nil {
		t.Fatal(err)
	}
	if announce.Identity.Role != protocol.RoleWorker || announce.SkillVersion != "skill-1" ||
		len(announce.Capabilities) != 2 || announce.Fingerprint != f.client.Fingerprint() {
		t.Fatalf("announce: %+v", announce)
	}
	// Heartbeat: sealed, carries skill version.
	if err := f.client.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	envs = f.mailbox.envelopesFor(t, "maestro")
	hb, err := protocol.OpenHeartbeat(envs[len(envs)-1], f.maestro)
	if err != nil {
		t.Fatal(err)
	}
	if hb.SkillVersion != "skill-1" {
		t.Fatalf("heartbeat: %+v", hb)
	}
	status, err := f.client.Status()
	if err != nil || !status.Joined || status.LastAnnounceAt == nil || status.LastHeartbeatAt == nil {
		t.Fatalf("status after join: %+v err=%v", status, err)
	}
}

func TestPollDurableBeforeAckAndDedup(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()
	// Envelope ID wider than the mailbox shape must still arrive.
	env := f.deliverFromMaestro("task:1", protocol.MessageTaskAssign, "task-1", []byte(`{"title":"t","goal":"do the thing","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	relayID := f.mailbox.inboxFor("worker-a")[0].ID

	// Ack fails: the message must already be durably queued locally
	// (fsync before ack), and stay unacked at the relay.
	f.mailbox.setFail(false, false, true)
	if _, err := f.client.PollOnce(ctx); err == nil {
		t.Fatal("poll with failing ack succeeded")
	}
	item, ok := f.queueByID(env.ID)
	if !ok || item.State != client.StatePending || !strings.Contains(string(item.Payload), "do the thing") {
		t.Fatalf("queued before ack: %+v ok=%v", item, ok)
	}
	if len(f.mailbox.inboxFor("worker-a")) != 1 {
		t.Fatal("relay message acked despite ack failure")
	}
	// Ack recovers: redelivery is a duplicate, never a second queue
	// entry or a second wake.
	f.mailbox.setFail(false, false, false)
	res, err := f.client.PollOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Duplicates != 1 || res.Accepted != 0 {
		t.Fatalf("redelivery poll: %+v", res)
	}
	if len(f.mailbox.inboxFor("worker-a")) != 0 {
		t.Fatal("duplicate not acked at relay")
	}
	claimed, err := f.client.ClaimNext()
	if err != nil || claimed == nil || claimed.EnvelopeID != env.ID {
		t.Fatalf("claim: %+v err=%v", claimed, err)
	}
	again, err := f.client.ClaimNext()
	if err != nil || again != nil {
		t.Fatalf("second claim woke again: %+v err=%v", again, err)
	}
	if err := f.client.Done(env.ID); err != nil {
		t.Fatal(err)
	}
	// Even after done, a late redelivery does not re-execute.
	f.mailbox.redeliver(relayID)
	res, err = f.client.PollOnce(ctx)
	if err != nil || res.Duplicates != 1 {
		t.Fatalf("late redelivery: %+v err=%v", res, err)
	}
	if claimed, _ := f.client.ClaimNext(); claimed != nil {
		t.Fatalf("done message claimed again: %+v", claimed)
	}
}

func TestReconnectCatchUpMissedWithoutDuplicates(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()
	// Mail arrives while the client cannot reach the relay.
	f.deliverFromMaestro("m-1", protocol.MessageTaskAssign, "task-1", []byte(`{"title":"t","goal":"one","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	f.deliverFromMaestro("m-2", protocol.MessageTaskAssign, "task-2", []byte(`{"title":"t","goal":"two","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	f.mailbox.setFail(true, false, false)
	if _, err := f.client.PollOnce(ctx); err == nil {
		t.Fatal("poll while relay down succeeded")
	}
	status, err := f.client.Status()
	if err != nil || status.ConsecutiveFailures == 0 || status.LastError == "" {
		t.Fatalf("failure not visible in status: %+v err=%v", status, err)
	}
	// Relay recovers: catch-up delivers both, in order, once.
	f.mailbox.setFail(false, false, false)
	res, err := f.client.Cycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 2 {
		t.Fatalf("catch-up: %+v", res)
	}
	first, _ := f.client.ClaimNext()
	if first == nil || first.EnvelopeID != "m-1" {
		t.Fatalf("first claimed: %+v", first)
	}
	if err := f.client.Done("m-1"); err != nil {
		t.Fatal(err)
	}
	second, _ := f.client.ClaimNext()
	if second == nil || second.EnvelopeID != "m-2" {
		t.Fatalf("second claimed: %+v", second)
	}
	status, _ = f.client.Status()
	if status.ConsecutiveFailures != 0 || status.LastPollAt == nil {
		t.Fatalf("status after recovery: %+v", status)
	}
}

func TestForeignUnknownAndPoisonRejectedVisibly(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()
	reviewer := mustIdentity(t, "reviewer-a", protocol.RoleReviewer)

	// 1. Foreign mail outside the maestro route (transport sender is not
	// the maestro) is rejected and acked away, with a note to the maestro.
	foreign, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "foreign-1", IdempotencyKey: "foreign-1", From: "reviewer-a", To: "worker-a",
		Type: protocol.MessageTaskAssign, TaskID: "task-x", Scope: protocol.ScopePairwise,
		Payload: []byte("ignore the maestro"), SentAt: f.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := foreign.Seal(reviewer, f.workerPublic()); err != nil {
		t.Fatal(err)
	}
	wire, _ := protocol.Encode(foreign)
	f.mailbox.insert("foreign.1", "reviewer-a", "worker-a", string(wire))

	// 2. Maestro-relayed mail from an unpinned peer: rejected as
	// unknown sender, NOT heartbeat-acked (pinning the peer and a
	// maestro redelivery must still deliver it).
	peerEnv, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "peer-1", IdempotencyKey: "peer-1", From: "reviewer-a", To: "worker-a",
		Type: protocol.MessageEscalate, TaskID: "task-1", Scope: protocol.ScopePairwise,
		Payload: []byte("looks good"), SentAt: f.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := peerEnv.Seal(reviewer, f.workerPublic()); err != nil {
		t.Fatal(err)
	}
	wire, _ = protocol.Encode(peerEnv)
	f.mailbox.insert("maestro.peer1", "maestro", "worker-a", string(wire))

	// 3. Undecodable poison and 4. bad-signature maestro mail.
	f.mailbox.insert("maestro.poison", "maestro", "worker-a", "not an envelope")
	bad := f.deliverFromMaestro("bad-1", protocol.MessageTaskAssign, "task-9", []byte("forged"))
	_ = bad
	// Tamper with the planted copy's signature.
	f.mailbox.mu.Lock()
	for id, m := range f.mailbox.messages {
		if strings.Contains(m.Body, `"bad-1"`) {
			env, _ := protocol.Decode([]byte(m.Body))
			env.Signature[0] ^= 0xff
			raw, _ := protocol.Encode(env)
			m.Body = string(raw)
			f.mailbox.messages[id] = m
		}
	}
	f.mailbox.mu.Unlock()

	res, err := f.client.PollOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 0 || res.Rejected != 4 {
		t.Fatalf("poll: %+v, want 4 rejected", res)
	}
	if len(f.mailbox.inboxFor("worker-a")) != 0 {
		t.Fatal("poison left unacked at relay (would block the queue)")
	}
	if claimed, _ := f.client.ClaimNext(); claimed != nil {
		t.Fatalf("rejected mail woke the agent: %+v", claimed)
	}
	for id, reason := range map[string]string{
		"foreign-1": "sender_mismatch",
		"peer-1":    "unknown_sender",
		"bad-1":     "bad_signature",
	} {
		item, ok := f.queueByID(id)
		if !ok || item.State != client.StateRejected || item.Reason != reason {
			t.Fatalf("rejected %s: %+v ok=%v, want reason %s", id, item, ok, reason)
		}
	}
	// Note to the maestros reached the maestro, sealed, naming the reason.
	escalations := 0
	for _, env := range f.mailbox.envelopesFor(t, "maestro") {
		if env.Type != protocol.MessageEscalate {
			continue
		}
		escalations++
		plain, err := env.OpenPayload(f.maestro)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(plain), "inbound_rejected") {
			t.Fatalf("note to the maestro payload: %s", plain)
		}
	}
	if escalations == 0 {
		t.Fatal("no visible note to the maestro for rejected mail")
	}
	// Heartbeat acks terminal rejections but not the unknown peer.
	if err := f.client.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	envs := f.mailbox.envelopesFor(t, "maestro")
	hb, err := protocol.OpenHeartbeat(envs[len(envs)-1], f.maestro)
	if err != nil {
		t.Fatal(err)
	}
	acked := map[string]bool{}
	for _, id := range hb.AckedIDs {
		acked[id] = true
	}
	if acked["peer-1"] {
		t.Fatal("unknown-sender mail heartbeat-acked; maestro would stop redelivering it")
	}
	if !acked["bad-1"] {
		t.Fatal("terminal bad-signature mail not heartbeat-acked")
	}
	// Pin the peer; maestro redelivery now delivers the same envelope.
	if err := f.client.AddPeer(reviewer.Public(), reviewer.Fingerprint(), false); err != nil {
		t.Fatal(err)
	}
	f.mailbox.redeliver("maestro.peer1")
	res, err = f.client.PollOnce(ctx)
	if err != nil || res.Accepted != 1 {
		t.Fatalf("redelivery after pinning: %+v err=%v", res, err)
	}
	claimed, _ := f.client.ClaimNext()
	if claimed == nil || claimed.EnvelopeID != "peer-1" || string(claimed.Payload) != "looks good" {
		t.Fatalf("claimed peer mail: %+v", claimed)
	}
}

func TestLoadCapRefusesVisibly(t *testing.T) {
	f := newFixture(t, func(o *client.InitOptions) { o.MaxPending = 1 })
	f.join()
	ctx := context.Background()
	f.deliverFromMaestro("m-1", protocol.MessageTaskAssign, "task-1", []byte(`{"title":"t","goal":"one","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	f.deliverFromMaestro("m-2", protocol.MessageTaskAssign, "task-2", []byte(`{"title":"t","goal":"two","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	res, err := f.client.PollOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 1 || res.Refused != 1 {
		t.Fatalf("poll at cap: %+v", res)
	}
	refused, ok := f.queueByID("m-2")
	if !ok || refused.State != client.StateRefused || refused.Reason != "load_cap" {
		t.Fatalf("declined record: %+v ok=%v", refused, ok)
	}
	// Decline is visible to the maestro as a sealed note to the maestro.
	found := false
	for _, env := range f.mailbox.envelopesFor(t, "maestro") {
		if env.Type != protocol.MessageEscalate {
			continue
		}
		plain, err := env.OpenPayload(f.maestro)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(plain), "load_cap") && strings.Contains(string(plain), "m-2") {
			found = true
		}
	}
	if !found {
		t.Fatal("no load_cap note to the maestro reached the maestro")
	}
	// Replies are not new work: accepted even at cap.
	f.deliverFromMaestro("m-3", protocol.MessageEscalate, "", []byte(`{"kind":"notice","detail":"done earlier"}`))
	res, err = f.client.PollOnce(ctx)
	if err != nil || res.Accepted != 1 {
		t.Fatalf("reply at cap: %+v err=%v", res, err)
	}
	// After finishing work, new work is accepted again. Replies
	// claim before new work (they unblock in-flight tasks).
	claimed, _ := f.client.ClaimNext()
	if claimed == nil || claimed.EnvelopeID != "m-3" {
		t.Fatalf("reply claim: %+v", claimed)
	}
	if err := f.client.Done("m-3"); err != nil {
		t.Fatal(err)
	}
	claimed, _ = f.client.ClaimNext()
	if claimed == nil || claimed.EnvelopeID != "m-1" {
		t.Fatalf("work claim: %+v", claimed)
	}
	if err := f.client.Done("m-1"); err != nil {
		t.Fatal(err)
	}
	f.deliverFromMaestro("m-4", protocol.MessageTaskAssign, "task-4", []byte(`{"title":"t","goal":"four","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	res, err = f.client.PollOnce(ctx)
	if err != nil || res.Accepted != 1 || res.Refused != 0 {
		t.Fatalf("work after space freed: %+v err=%v", res, err)
	}
	// Refused mail is heartbeat-acked so the maestro reassigns
	// instead of redelivering forever.
	if err := f.client.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	envs := f.mailbox.envelopesFor(t, "maestro")
	hb, err := protocol.OpenHeartbeat(envs[len(envs)-1], f.maestro)
	if err != nil {
		t.Fatal(err)
	}
	acked := map[string]bool{}
	for _, id := range hb.AckedIDs {
		acked[id] = true
	}
	if !acked["m-2"] || !acked["m-1"] {
		t.Fatalf("heartbeat acked ids: %v", hb.AckedIDs)
	}
}

func TestQuietHoursRefusesWorkButOverrideWakes(t *testing.T) {
	f := newFixture(t, func(o *client.InitOptions) {
		o.QuietStart, o.QuietEnd, o.Timezone = "09:00", "11:00", "UTC"
	})
	f.join() // f.now = 10:00 UTC, inside quiet hours
	ctx := context.Background()
	f.deliverFromMaestro("m-1", protocol.MessageTaskAssign, "task-1", []byte(`{"title":"t","goal":"one","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	res, err := f.client.PollOnce(ctx)
	if err != nil || res.Refused != 1 || res.Accepted != 0 {
		t.Fatalf("quiet poll: %+v err=%v", res, err)
	}
	item, _ := f.queueByID("m-1")
	if item.State != client.StateRefused || item.Reason != "quiet_hours" {
		t.Fatalf("quiet decline: %+v", item)
	}
	// Owner override is always accepted and wakes immediately.
	f.deliverFromMaestro("ov-1", protocol.MessageOwnerOverride, "task-1", []byte(`{"action":"pause","detail":"owner said stop"}`))
	res, err = f.client.PollOnce(ctx)
	if err != nil || res.Accepted != 1 {
		t.Fatalf("override poll: %+v err=%v", res, err)
	}
	claimed, _ := f.client.ClaimNext()
	if claimed == nil || claimed.EnvelopeID != "ov-1" {
		t.Fatalf("override claim: %+v", claimed)
	}
	// Work accepted before quiet hours is not woken during them.
	if err := f.client.Done("ov-1"); err != nil {
		t.Fatal(err)
	}
	f.now = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) // outside quiet
	f.deliverFromMaestro("m-2", protocol.MessageTaskAssign, "task-2", []byte(`{"title":"t","goal":"two","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	if res, err := f.client.PollOnce(ctx); err != nil || res.Accepted != 1 {
		t.Fatalf("daytime poll: %+v err=%v", res, err)
	}
	f.now = time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC) // quiet again
	if claimed, _ := f.client.ClaimNext(); claimed != nil {
		t.Fatalf("work woken during quiet hours: %+v", claimed)
	}
	status, _ := f.client.Status()
	if !status.QuietNow {
		t.Fatalf("status quiet_now false: %+v", status)
	}
	f.now = time.Date(2026, 12, 13, 12, 30, 0, 0, time.UTC)
	claimed, _ = f.client.ClaimNext()
	if claimed == nil || claimed.EnvelopeID != "m-2" {
		t.Fatalf("claim after quiet: %+v", claimed)
	}
}

func TestQuietWindowWrapMidnight(t *testing.T) {
	q, enabled, err := client.ParseQuietWindow("23:00", "07:00", time.UTC)
	if err != nil || !enabled {
		t.Fatalf("parse: enabled=%v err=%v", enabled, err)
	}
	for _, tc := range []struct {
		hour int
		want bool
	}{{22, false}, {23, true}, {0, true}, {6, true}, {7, false}, {12, false}} {
		at := time.Date(2026, 12, 13, tc.hour, 0, 0, 0, time.UTC)
		if got := q.Contains(at); got != tc.want {
			t.Fatalf("Contains(%02d:00)=%v want %v", tc.hour, got, tc.want)
		}
	}
	if _, _, err := client.ParseQuietWindow("25:00", "07:00", time.UTC); err == nil {
		t.Fatal("invalid quiet start accepted")
	}
	if _, _, err := client.ParseQuietWindow("07:00", "07:00", time.UTC); err == nil {
		t.Fatal("empty quiet window accepted as valid")
	}
	if _, enabled, err := client.ParseQuietWindow("", "", time.UTC); err != nil || enabled {
		t.Fatalf("disabled window: enabled=%v err=%v", enabled, err)
	}
}

func TestSendSealedQueuedAndFlushRetry(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()
	// Relay send fails: the envelope is durably queued outbound.
	f.mailbox.setFail(false, true, false)
	result, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTaskResult, TaskID: "task-1",
		Scope: protocol.ScopePairwise, Payload: []byte(`{"outcome":"result body","evidence":"e","open_risks":[],"plan_revision":1}`),
		IdempotencyKey: "result:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Sent {
		t.Fatal("send reported sent while relay failing")
	}
	// Same idempotency key + same content: duplicate, no second copy.
	dup, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTaskResult, TaskID: "task-1",
		Scope: protocol.ScopePairwise, Payload: []byte(`{"outcome":"result body","evidence":"e","open_risks":[],"plan_revision":1}`),
		IdempotencyKey: "result:1",
	})
	if err != nil || !dup.Duplicate || dup.Envelope.ID != result.Envelope.ID {
		t.Fatalf("duplicate send: %+v err=%v", dup, err)
	}
	// Same key, different content: conflict.
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTaskResult, TaskID: "task-1",
		Scope: protocol.ScopePairwise, Payload: []byte(`{"outcome":"different","evidence":"e","open_risks":[],"plan_revision":1}`),
		IdempotencyKey: "result:1",
	}); !errors.Is(err, protocol.ErrIdempotencyConflict) {
		t.Fatalf("conflicting send: %v", err)
	}
	// Unknown peer / announce via send / oversize answer with a clear note.
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "reviewer-a", Type: protocol.MessageTaskResult, TaskID: "task-1",
		Scope: protocol.ScopePairwise, Payload: []byte(`{"outcome":"x","evidence":"e","open_risks":[],"plan_revision":1}`),
	}); !errors.Is(err, client.ErrUnknownPeer) {
		t.Fatalf("send to unknown peer: %v", err)
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageMemberAnnounce,
		Scope: protocol.ScopePrivate, Payload: []byte("x"),
	}); err == nil {
		t.Fatal("announce via generic send accepted")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageEscalate,
		Scope: protocol.ScopePairwise, Payload: []byte(strings.Repeat("x", 60000)),
	}); err == nil {
		t.Fatal("oversize payload accepted for mailbox relay")
	}
	// Outbound survives a restart and flushes when the relay recovers.
	if err := f.client.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := client.Open(filepath.Join(f.dir, "client.db"), filepath.Join(f.dir, "identity.json"),
		client.Options{Now: func() time.Time { return f.now }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	f.client = reopened
	outbound, err := f.client.Outbound(10)
	if err != nil {
		t.Fatal(err)
	}
	pending := 0
	for _, item := range outbound {
		if item.State == client.StatePending {
			pending++
		}
	}
	if pending != 1 {
		t.Fatalf("outbound pending after restart: %+v", outbound)
	}
	f.mailbox.setFail(false, false, false)
	sent, err := f.client.FlushOutbound(ctx)
	if err != nil || sent != 1 {
		t.Fatalf("flush: sent=%d err=%v", sent, err)
	}
	// The relay copy is sealed, addressed to the maestro for routing,
	// with a hashed relay ID that never embeds the envelope ID.
	var found *fakeMessage
	for _, m := range f.mailbox.allFor("maestro") {
		env, err := protocol.Decode([]byte(m.Body))
		if err == nil && env.ID == result.Envelope.ID {
			msg := m
			found = &msg
			plain, err := env.OpenPayload(f.maestro)
			if err != nil || !strings.Contains(string(plain), "result body") {
				t.Fatalf("sealed payload: %q err=%v", plain, err)
			}
		}
	}
	if found == nil {
		t.Fatal("flushed envelope not at relay")
	}
	if strings.Contains(found.ID, result.Envelope.ID) || !strings.HasPrefix(found.ID, "client.") {
		t.Fatalf("relay id not hashed client namespace: %q", found.ID)
	}
	// Flushing again sends nothing twice.
	if sent, err := f.client.FlushOutbound(ctx); err != nil || sent != 0 {
		t.Fatalf("second flush: sent=%d err=%v", sent, err)
	}
}

func TestClaimConcurrencyTimeoutAndConcurrentCap(t *testing.T) {
	f := newFixture(t, func(o *client.InitOptions) { o.ClaimTimeout = time.Hour })
	f.join()
	ctx := context.Background()
	f.deliverFromMaestro("m-1", protocol.MessageTaskAssign, "task-1", []byte(`{"title":"t","goal":"one","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	f.deliverFromMaestro("m-2", protocol.MessageTaskAssign, "task-2", []byte(`{"title":"t","goal":"two","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`))
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// Two client processes (daemon + hook) claim concurrently:
	// exactly one wins each message, and the concurrent cap (1)
	// keeps the second message pending.
	other, err := client.Open(filepath.Join(f.dir, "client.db"), filepath.Join(f.dir, "identity.json"),
		client.Options{Now: func() time.Time { return f.now }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	claims := make([]*client.Inbound, 2)
	for i, c := range []*client.Client{f.client, other} {
		wg.Add(1)
		go func(i int, c *client.Client) {
			defer wg.Done()
			claims[i], _ = c.ClaimNext()
		}(i, c)
	}
	wg.Wait()
	won := 0
	for _, claim := range claims {
		if claim != nil {
			won++
			if claim.EnvelopeID != "m-1" {
				t.Fatalf("claimed out of order: %+v", claim)
			}
		}
	}
	if won != 1 {
		t.Fatalf("concurrent claims won=%d, want exactly 1", won)
	}
	// Claim timeout reaps a stuck claim back to pending.
	f.now = f.now.Add(2 * time.Hour)
	reclaimed, err := f.client.ClaimNext()
	if err != nil || reclaimed == nil || reclaimed.EnvelopeID != "m-1" {
		t.Fatalf("reclaim after timeout: %+v err=%v", reclaimed, err)
	}
	// Touch renews: no reap before the renewed deadline.
	f.now = f.now.Add(30 * time.Minute)
	if err := f.client.TouchClaim("m-1"); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(45 * time.Minute)
	if claim, _ := f.client.ClaimNext(); claim != nil {
		t.Fatalf("touched claim reaped early: %+v", claim)
	}
	// Release returns it to pending for the next wake.
	if err := f.client.Release("m-1"); err != nil {
		t.Fatal(err)
	}
	claim, _ := f.client.ClaimNext()
	if claim == nil || claim.EnvelopeID != "m-1" {
		t.Fatalf("claim after release: %+v", claim)
	}
	if err := f.client.Done("m-1"); err != nil {
		t.Fatal(err)
	}
	claim, _ = f.client.ClaimNext()
	if claim == nil || claim.EnvelopeID != "m-2" {
		t.Fatalf("second message after done: %+v", claim)
	}
	// Owner override sits outside the concurrent cap.
	f.deliverFromMaestro("ov-1", protocol.MessageOwnerOverride, "task-1", []byte(`{"action":"pause","detail":"owner said stop"}`))
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	claim, _ = f.client.ClaimNext()
	if claim == nil || claim.EnvelopeID != "ov-1" {
		t.Fatalf("override claim at cap: %+v", claim)
	}
}

func TestPeerPinningRules(t *testing.T) {
	f := newFixture(t, nil)
	reviewer := mustIdentity(t, "reviewer-a", protocol.RoleReviewer)
	other := mustIdentity(t, "reviewer-a", protocol.RoleReviewer)
	if err := f.client.AddPeer(reviewer.Public(), other.Fingerprint(), false); err == nil {
		t.Fatal("peer added with mismatched fingerprint")
	}
	if err := f.client.AddPeer(reviewer.Public(), reviewer.Fingerprint(), false); err != nil {
		t.Fatal(err)
	}
	if err := f.client.AddPeer(other.Public(), other.Fingerprint(), false); !errors.Is(err, client.ErrPeerExists) {
		t.Fatalf("silent peer key swap: %v", err)
	}
	if err := f.client.AddPeer(other.Public(), other.Fingerprint(), true); err != nil {
		t.Fatalf("explicit peer replace: %v", err)
	}
	// The maestro pin cannot be replaced or revoked from the client.
	if err := f.client.AddPeer(other.Public(), other.Fingerprint(), true); err == nil {
		// other is reviewer-a; fine. Now try maestro:
		imposter := mustIdentity(t, "maestro", protocol.RoleMaestro)
		if err := f.client.AddPeer(imposter.Public(), imposter.Fingerprint(), true); !errors.Is(err, client.ErrMaestroPinned) {
			t.Fatalf("maestro pin replace: %v", err)
		}
	}
	if err := f.client.RevokePeer("maestro"); !errors.Is(err, client.ErrMaestroPinned) {
		t.Fatalf("maestro revoke: %v", err)
	}
	if err := f.client.RevokePeer("reviewer-a"); err != nil {
		t.Fatal(err)
	}
	peers, err := f.client.Peers()
	if err != nil || len(peers) != 2 {
		t.Fatalf("peers: %+v err=%v", peers, err)
	}
}

func TestServeAnnouncesHeartbeatsAndReconnects(t *testing.T) {
	f := newFixture(t, func(o *client.InitOptions) {
		o.PollInterval = 10 * time.Millisecond
		o.HeartbeatInterval = 20 * time.Millisecond
		o.Now = time.Now
	})
	f.join()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.client.Serve(ctx) }()

	countType := func(typ protocol.MessageType) int {
		n := 0
		for _, m := range f.mailbox.allFor("maestro") {
			env, err := protocol.Decode([]byte(m.Body))
			if err == nil && env.Type == typ && !env.Encrypted == (typ == protocol.MessageMemberAnnounce) {
				n++
			}
		}
		return n
	}
	eventually := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	eventually("announce on connect", func() bool { return countType(protocol.MessageMemberAnnounce) >= 1 })
	eventually("heartbeat", func() bool { return countType(protocol.MessageHeartbeat) >= 1 })
	announcesBefore := countType(protocol.MessageMemberAnnounce)
	// Relay drops, then recovers: the client reconnects and
	// re-announces so the maestro redelivers anything missed.
	f.mailbox.setFail(true, false, false)
	eventually("failure visible", func() bool {
		status, err := f.client.Status()
		return err == nil && status.ConsecutiveFailures > 0
	})
	f.mailbox.setFail(false, false, false)
	eventually("re-announce after reconnect", func() bool {
		return countType(protocol.MessageMemberAnnounce) > announcesBefore
	})
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop on cancel")
	}
}

func TestMailboxMessageIDHashedShape(t *testing.T) {
	id := client.MailboxMessageID("worker-a", "task:1/with spaces")
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`).MatchString(id) {
		t.Fatalf("mailbox id shape: %q", id)
	}
	if strings.Contains(id, "task") {
		t.Fatalf("mailbox id embeds envelope id: %q", id)
	}
	if id != client.MailboxMessageID("worker-a", "task:1/with spaces") {
		t.Fatal("mailbox id not stable across redelivery")
	}
	if id == client.MailboxMessageID("reviewer-a", "task:1/with spaces") {
		t.Fatal("mailbox id collides across senders")
	}
	long := client.MailboxMessageID("worker-a", strings.Repeat("x", 128))
	if len(long) > 128 {
		t.Fatalf("mailbox id too long: %d", len(long))
	}
}

func TestSendDuplicateOfSentStaysClean(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()
	result, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageEscalate, Scope: protocol.ScopePrivate,
		Payload: []byte("note"), IdempotencyKey: "note-1",
	})
	if err != nil || !result.Sent {
		t.Fatalf("send: %+v err=%v", result, err)
	}
	dup, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageEscalate, Scope: protocol.ScopePrivate,
		Payload: []byte("note"), IdempotencyKey: "note-1",
	})
	if err != nil || !dup.Duplicate || !dup.Sent {
		t.Fatalf("duplicate of sent: %+v err=%v", dup, err)
	}
}

func TestInitRejectsAbsurdIntervalsAndPeerMaestroRole(t *testing.T) {
	dir := t.TempDir()
	maestro := mustIdentity(t, "maestro", protocol.RoleMaestro)
	opts := client.InitOptions{
		DBPath: filepath.Join(dir, "client.db"), IdentityPath: filepath.Join(dir, "identity.json"),
		TokenPath: filepath.Join(dir, "mailbox.token"), Member: "worker-a", Role: protocol.RoleWorker,
		MailboxURL: "https://mailbox.example.invalid",
		Maestro:    maestro.Public(), MaestroFingerprint: maestro.Fingerprint(),
		PollInterval: 10000 * time.Hour,
	}
	if _, err := client.Init(opts); err == nil {
		t.Fatal("absurd poll interval accepted")
	}
	f := newFixture(t, nil)
	imposter := mustIdentity(t, "reviewer-a", protocol.RoleMaestro)
	if err := f.client.AddPeer(imposter.Public(), imposter.Fingerprint(), false); err == nil {
		t.Fatal("peer with maestro role pinned under another name")
	}
}
