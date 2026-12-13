package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
)

// Minimal relay mirroring the Worker, for CLI tests.
type relay struct {
	mu       sync.Mutex
	invites  map[string]string
	tokens   map[string]string
	messages map[string]*relayMessage
	order    []string
}

type relayMessage struct {
	sender, recipient, body string
	acked                   bool
}

func (r *relay) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/join", func(w http.ResponseWriter, req *http.Request) {
		var body struct{ Member, Invite string }
		json.NewDecoder(req.Body).Decode(&body)
		r.mu.Lock()
		defer r.mu.Unlock()
		if member, ok := r.invites[body.Invite]; !ok || member != body.Member {
			w.WriteHeader(401)
			return
		}
		delete(r.invites, body.Invite)
		token := "token-" + body.Member
		r.tokens[token] = body.Member
		json.NewEncoder(w).Encode(map[string]string{"member": body.Member, "token": token})
	})
	auth := func(req *http.Request) string {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.tokens[strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")]
	}
	mux.HandleFunc("/send", func(w http.ResponseWriter, req *http.Request) {
		sender := auth(req)
		if sender == "" {
			w.WriteHeader(401)
			return
		}
		var body struct{ ID, To, Body string }
		json.NewDecoder(req.Body).Decode(&body)
		r.mu.Lock()
		defer r.mu.Unlock()
		if existing, ok := r.messages[body.ID]; ok {
			if existing.sender == sender && existing.recipient == body.To && existing.body == body.Body {
				json.NewEncoder(w).Encode(map[string]any{"queued": true, "duplicate": true})
				return
			}
			w.WriteHeader(409)
			return
		}
		r.messages[body.ID] = &relayMessage{sender, body.To, body.Body, false}
		r.order = append(r.order, body.ID)
		json.NewEncoder(w).Encode(map[string]any{"queued": true})
	})
	mux.HandleFunc("/inbox", func(w http.ResponseWriter, req *http.Request) {
		member := auth(req)
		if member == "" {
			w.WriteHeader(401)
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		type msg struct {
			ID        string `json:"id"`
			Sender    string `json:"sender"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
		}
		out := []msg{}
		for _, id := range r.order {
			m := r.messages[id]
			if m.recipient == member && !m.acked {
				out = append(out, msg{id, m.sender, m.body, "2026-12-13T10:00:00Z"})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"member": member, "messages": out})
	})
	mux.HandleFunc("/ack", func(w http.ResponseWriter, req *http.Request) {
		member := auth(req)
		if member == "" {
			w.WriteHeader(401)
			return
		}
		var body struct{ ID string }
		json.NewDecoder(req.Body).Decode(&body)
		r.mu.Lock()
		defer r.mu.Unlock()
		m, ok := r.messages[body.ID]
		if !ok || m.recipient != member {
			w.WriteHeader(404)
			return
		}
		m.acked = true
		json.NewEncoder(w).Encode(map[string]any{"acked": true})
	})
	return mux
}

func TestClientCLIEndToEnd(t *testing.T) {
	dir := t.TempDir()
	r := &relay{
		invites:  map[string]string{"mailbox-invite": "worker-a"},
		tokens:   map[string]string{},
		messages: map[string]*relayMessage{},
	}
	server := httptest.NewServer(r.handler())
	defer server.Close()

	maestro, err := protocol.GenerateIdentity("maestro", protocol.RoleMaestro)
	if err != nil {
		t.Fatal(err)
	}
	maestroPub, _ := json.Marshal(maestro.Public())
	maestroFile := filepath.Join(dir, "maestro-public.json")
	if err := os.WriteFile(maestroFile, maestroPub, 0o644); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"CLIENT_DB":          filepath.Join(dir, "client.db"),
		"CLIENT_IDENTITY":    filepath.Join(dir, "identity.json"),
		"CLIENT_TOKEN_FILE":  filepath.Join(dir, "mailbox.token"),
		"CLIENT_MAILBOX_URL": server.URL,
	}
	run := func(args ...string) (string, string, int) {
		var stdout, stderr bytes.Buffer
		code := runContext(context.Background(), args, &stdout, &stderr,
			func(key string) string { return env[key] })
		return stdout.String(), stderr.String(), code
	}

	// Usage and unknown commands.
	if _, _, code := run(); code != 2 {
		t.Fatalf("no args code=%d", code)
	}
	if _, _, code := run("bogus"); code != 2 {
		t.Fatalf("bogus code=%d", code)
	}
	// Init pins the maestro fingerprint.
	out, errOut, code := run("init", "--member", "worker-a", "--role", "worker",
		"--skill", "skill-1", "--capabilities", "go,research",
		"--maestro-identity-file", maestroFile,
		"--maestro-fingerprint", maestro.Fingerprint())
	if code != 0 {
		t.Fatalf("init code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "fingerprint:") {
		t.Fatalf("init output: %s", out)
	}
	// Hook before any mail: silent.
	out, _, code = run("hook")
	if code != 0 || strings.TrimSpace(out) != "silent" {
		t.Fatalf("hook empty: code=%d out=%q", code, out)
	}
	// Secrets never pass through flags: join needs the env invite.
	if _, _, code := run("join-mailbox"); code == 0 {
		t.Fatal("join-mailbox without env invite succeeded")
	}
	env["CLIENT_MAILBOX_INVITE"] = "mailbox-invite"
	if out, errOut, code := run("join-mailbox"); code != 0 {
		t.Fatalf("join-mailbox code=%d out=%s stderr=%s", code, out, errOut)
	}
	env["CLIENT_INVITE"] = "protocol-invite-secret"
	if out, errOut, code := run("join"); code != 0 {
		t.Fatalf("join code=%d out=%s stderr=%s", code, out, errOut)
	}
	if out, _, code := run("health"); code != 0 || !strings.Contains(out, "mailbox ok") {
		t.Fatalf("health code=%d out=%s", code, out)
	}
	if out, _, code := run("announce"); code != 0 {
		t.Fatalf("announce code=%d out=%s", code, out)
	}
	if out, _, code := run("heartbeat"); code != 0 {
		t.Fatalf("heartbeat code=%d out=%s", code, out)
	}
	out, _, code = run("status")
	if code != 0 || !strings.Contains(out, "worker-a") || !strings.Contains(out, "joined=true") {
		t.Fatalf("status code=%d out=%s", code, out)
	}

	// Maestro work arrives at the relay; poll queues it; the hook
	// adapter wakes exactly once with the payload.
	identityRaw, err := os.ReadFile(env["CLIENT_IDENTITY"])
	if err != nil {
		t.Fatal(err)
	}
	workerID, err := protocol.ImportIdentity(identityRaw)
	if err != nil {
		t.Fatal(err)
	}
	env2, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "m-1", IdempotencyKey: "m-1", From: "maestro", To: "worker-a",
		Type: protocol.MessageTaskAssign, TaskID: "task-1", Scope: protocol.ScopePairwise,
		Payload: []byte(`{"title":"t","goal":"do it","scope_of_work":"s","sensitivity":"normal","classification_reason":"routine","sensitive_actions":[],"owner_approval":"not_required","plan_revision":1,"side_effect_class":"repeatable","deliverable":"d","assignment_mode":"named","contract":{"context_handle":"ctx-task-1","file_scope":["scope_of_work"],"tools":["exec","read","write"],"time_budget_seconds":14400,"allowed_actions":["read","test","write"],"required_evidence":["execution_receipt"]}}`), SentAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env2.Seal(maestro, workerID.Public()); err != nil {
		t.Fatal(err)
	}
	wire, _ := protocol.Encode(env2)
	r.mu.Lock()
	r.messages["maestro.abc"] = &relayMessage{"maestro", "worker-a", string(wire), false}
	r.order = append(r.order, "maestro.abc")
	r.mu.Unlock()

	out, errOut, code = run("poll")
	if code != 0 || !strings.Contains(out, "accepted=1") {
		t.Fatalf("poll code=%d out=%s stderr=%s", code, out, errOut)
	}
	out, _, code = run("hook")
	if code != 0 || !strings.HasPrefix(out, "wake\n") || !strings.Contains(out, "do it") ||
		!strings.Contains(out, `"envelope_id":"m-1"`) {
		t.Fatalf("hook wake: code=%d out=%s", code, out)
	}
	out, _, code = run("hook")
	if code != 0 || strings.TrimSpace(out) != "silent" {
		t.Fatalf("second hook: code=%d out=%q", code, out)
	}
	out, _, code = run("queue")
	if code != 0 || !strings.Contains(out, "m-1") || !strings.Contains(out, "claimed") {
		t.Fatalf("queue code=%d out=%s", code, out)
	}
	if out, _, code := run("done", "--id", "m-1"); code != 0 {
		t.Fatalf("done code=%d out=%s", code, out)
	}
	// Send a result back; it lands sealed at the maestro relay inbox.
	out, errOut, code = run("send", "--to", "maestro", "--type", "task.result",
		"--task", "task-1", "--payload", `{"outcome":"finished","evidence":"e","open_risks":[],"plan_revision":1}`)
	if code != 0 || !strings.Contains(out, "sent") {
		t.Fatalf("send code=%d out=%s stderr=%s", code, out, errOut)
	}
	// Config: quiet hours + load cap update visibly.
	out, errOut, code = run("config", "--quiet-start", "23:00", "--quiet-end", "07:00",
		"--timezone", "Africa/Cairo", "--max-pending", "3", "--skill", "skill-2")
	if code != 0 {
		t.Fatalf("config code=%d out=%s stderr=%s", code, out, errOut)
	}
	out, _, _ = run("status")
	if !strings.Contains(out, "skill=skill-2") || !strings.Contains(out, "max_pending=3") {
		t.Fatalf("status after config: %s", out)
	}
	// Peers list shows the pinned maestro.
	out, _, code = run("peers")
	if code != 0 || !strings.Contains(out, "maestro") {
		t.Fatalf("peers code=%d out=%s", code, out)
	}
}
