package mailbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"muse-maestro-bridge/internal/mailbox"
)

// The mailbox transport is shared by the maestro service and the
// member client (ADR-0005): one implementation of the Worker relay
// contract, so the two sides cannot drift apart.

type relay struct {
	mu       sync.Mutex
	invites  map[string]string
	tokens   map[string]string
	messages map[string]relayMessage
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
		r.messages[body.ID] = relayMessage{sender: sender, recipient: body.To, body: body.Body}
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
		r.messages[body.ID] = m
		json.NewEncoder(w).Encode(map[string]any{"acked": true})
	})
	return mux
}

func TestMailboxSharedTransport(t *testing.T) {
	r := &relay{
		invites:  map[string]string{"invite-a": "worker-a", "invite-m": "maestro"},
		tokens:   map[string]string{},
		messages: map[string]relayMessage{},
	}
	server := httptest.NewServer(r.handler())
	defer server.Close()
	ctx := context.Background()

	if _, err := mailbox.Join(ctx, server.URL, "worker-a", "wrong", nil); !errors.Is(err, mailbox.ErrAuth) {
		t.Fatalf("bad invite join: %v, want ErrAuth", err)
	}
	token, err := mailbox.Join(ctx, server.URL, "worker-a", "invite-a", nil)
	if err != nil || token == "" {
		t.Fatalf("join: token=%q err=%v", token, err)
	}
	if _, err := mailbox.Join(ctx, server.URL, "worker-a", "invite-a", nil); !errors.Is(err, mailbox.ErrAuth) {
		t.Fatalf("invite reuse: %v, want ErrAuth", err)
	}
	maestroToken, err := mailbox.Join(ctx, server.URL, "maestro", "invite-m", nil)
	if err != nil {
		t.Fatal(err)
	}
	worker := &mailbox.Client{BaseURL: server.URL, Member: "worker-a", Token: token}
	maestro := &mailbox.Client{BaseURL: server.URL, Member: "maestro", Token: maestroToken}
	if err := worker.Health(ctx); err != nil {
		t.Fatal(err)
	}
	dup, err := worker.Send(ctx, "client.abc", "maestro", "body-1")
	if err != nil || dup {
		t.Fatalf("send: dup=%v err=%v", dup, err)
	}
	dup, err = worker.Send(ctx, "client.abc", "maestro", "body-1")
	if err != nil || !dup {
		t.Fatalf("resend: dup=%v err=%v, want duplicate", dup, err)
	}
	if _, err := worker.Send(ctx, "client.abc", "maestro", "other"); !errors.Is(err, mailbox.ErrConflict) {
		t.Fatalf("conflict: %v, want ErrConflict", err)
	}
	if _, err := worker.Send(ctx, "task:1", "maestro", "x"); !errors.Is(err, mailbox.ErrInvalidShape) {
		t.Fatalf("bad id shape: %v, want ErrInvalidShape", err)
	}
	if _, err := worker.Send(ctx, "client.big", "maestro", strings.Repeat("x", mailbox.MaxBody+1)); !errors.Is(err, mailbox.ErrTooLarge) {
		t.Fatalf("oversize: %v, want ErrTooLarge", err)
	}
	inbox, err := maestro.Inbox(ctx)
	if err != nil || len(inbox) != 1 || inbox[0].Sender != "worker-a" || inbox[0].Body != "body-1" {
		t.Fatalf("inbox: %+v err=%v", inbox, err)
	}
	if err := maestro.Ack(ctx, inbox[0].ID); err != nil {
		t.Fatal(err)
	}
	inbox, err = maestro.Inbox(ctx)
	if err != nil || len(inbox) != 0 {
		t.Fatalf("inbox after ack: %+v err=%v", inbox, err)
	}
	remote := &mailbox.Client{BaseURL: "http://example.com", Member: "worker-a", Token: token}
	if err := remote.Health(ctx); err == nil {
		t.Fatal("plaintext http to non-loopback accepted")
	}
}
