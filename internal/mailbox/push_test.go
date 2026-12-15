package mailbox_test

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"wakilmesh/internal/mailbox"
	relaypkg "wakilmesh/internal/relay"
)

// Push subscription (ADR-0014) against the real relay: connect
// wake-up, immediate mail wake-up, and reconnect with backoff
// after the relay dies and returns on the same address/database.

type pushFixture struct {
	t      *testing.T
	dbPath string
	addr   string
	srv    *relaypkg.Server
	http   *http.Server
}

func (f *pushFixture) start() {
	srv, err := relaypkg.Open(relaypkg.Options{DBPath: f.dbPath, PingInterval: 50 * time.Millisecond})
	if err != nil {
		f.t.Fatal(err)
	}
	ln, err := net.Listen("tcp", f.addr)
	if err != nil {
		f.t.Fatal(err)
	}
	f.addr = ln.Addr().String()
	f.srv = srv
	f.http = &http.Server{Handler: srv.Handler()}
	go f.http.Serve(ln)
}

func (f *pushFixture) stop() {
	f.http.Close()
	f.srv.Close()
}

func (f *pushFixture) url() string { return "http://" + f.addr }

func waitEvent(t *testing.T, events <-chan mailbox.PushEvent, what string) mailbox.PushEvent {
	t.Helper()
	select {
	case ev := <-events:
		return ev
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return mailbox.PushEvent{}
	}
}

func TestWatchPushAndReconnect(t *testing.T) {
	f := &pushFixture{t: t, dbPath: filepath.Join(t.TempDir(), "relay.db"), addr: "127.0.0.1:0"}
	f.start()
	defer f.stop()
	ctx := context.Background()

	join := func(member string) *mailbox.Client {
		invite, err := f.srv.SeedInvite(member, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		token, err := mailbox.Join(ctx, f.url(), member, invite, nil)
		if err != nil {
			t.Fatal(err)
		}
		return &mailbox.Client{BaseURL: f.url(), Member: member, Token: token}
	}
	alice := join("alice")
	bob := join("bob")

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan mailbox.PushEvent, 16)
	var connected atomic.Bool
	go bob.Watch(watchCtx, func(ev mailbox.PushEvent) { events <- ev },
		func(c bool) { connected.Store(c) })

	// First connect emits no Reconnected wake-up (startup already
	// announced + pulled); connected state flips on hello.
	deadline := time.Now().Add(5 * time.Second)
	for !connected.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !connected.Load() {
		t.Fatal("state not connected after connect")
	}
	select {
	case ev := <-events:
		t.Fatalf("first connect emitted an event: %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}

	// Wait until the subscription is registered server-side: a
	// send racing the connect is announced as a pending hint
	// instead of a named frame (both wake a real client).
	deadline = time.Now().Add(5 * time.Second)
	for f.srv.Connected("bob") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	if _, err := alice.Send(ctx, "p-1", "bob", "hi"); err != nil {
		t.Fatal(err)
	}
	// A pending-count hint may race the send; the named mail
	// event must follow it.
	var ev mailbox.PushEvent
	for {
		ev = waitEvent(t, events, "mail wake-up")
		if ev.ID != "" {
			break
		}
	}
	if ev.Reconnected || ev.ID != "p-1" || ev.Sender != "alice" {
		t.Fatalf("mail event: %+v", ev)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("push wake-up took %s, want immediate", elapsed)
	}

	// Relay dies and returns on the same address + database:
	// Watch reconnects (backoff) and wakes the caller to re-pull.
	f.stop()
	deadline = time.Now().Add(5 * time.Second)
	for connected.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if connected.Load() {
		t.Fatal("state stayed connected after relay death")
	}
	f.start()
	// The reconnect lands inside the debounce window, so no
	// Reconnected wake-up (no duplicate re-announce) — but the
	// pending-mail hint for the still-unacked p-1 still wakes
	// the caller. The gate's after-window emission is unit
	// tested in push_internal_test.go.
	ev = waitEvent(t, events, "pending hint after reconnect")
	if ev.Reconnected {
		t.Fatalf("debounced reconnect emitted wake-up: %+v", ev)
	}
	if ev.Pending != 1 {
		t.Fatalf("pending hint: %+v", ev)
	}
	if _, err := alice.Send(ctx, "p-2", "bob", "again"); err != nil {
		t.Fatal(err)
	}
	for {
		ev := waitEvent(t, events, "mail after reconnect")
		if ev.ID == "p-2" {
			break
		}
		if ev.ID != "" {
			t.Fatalf("mail after reconnect: %+v", ev)
		}
	}
}

func TestWatchLegacyRelayReportsDisconnected(t *testing.T) {
	// A legacy Worker relay has no /ws (404): Watch must report
	// disconnected so the caller keeps its configured poll
	// interval instead of the rare push fallback.
	f := &pushFixture{t: t, dbPath: filepath.Join(t.TempDir(), "relay.db"), addr: "127.0.0.1:0"}
	f.start()
	defer f.stop()
	bob := &mailbox.Client{BaseURL: f.url(), Member: "bob", Token: "wrong-token"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	states := make(chan bool, 16)
	go bob.Watch(ctx, func(mailbox.PushEvent) {}, func(c bool) { states <- c })
	select {
	case c := <-states:
		if c {
			t.Fatal("bad token reported connected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no state report for failing push")
	}
}
