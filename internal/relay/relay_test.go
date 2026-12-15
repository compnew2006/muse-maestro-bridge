package relay_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"wakilmesh/internal/mailbox"
	"wakilmesh/internal/relay"
)

// The relay must speak the Worker contract byte-for-byte in shape
// (ADR-0014) so the existing client and maestro work against it
// with unchanged tokens, plus WebSocket push.

type fixture struct {
	t      *testing.T
	dbPath string
	srv    *relay.Server
	http   *httptest.Server
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, dbPath: filepath.Join(t.TempDir(), "relay.db")}
	f.start()
	t.Cleanup(func() {
		f.http.Close()
		f.srv.Close()
	})
	return f
}

func (f *fixture) start() {
	srv, err := relay.Open(relay.Options{DBPath: f.dbPath, PingInterval: 50 * time.Millisecond})
	if err != nil {
		f.t.Fatal(err)
	}
	f.srv = srv
	f.http = httptest.NewServer(srv.Handler())
}

// restart simulates kill + relaunch on the same database file.
func (f *fixture) restart() {
	f.http.Close()
	if err := f.srv.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.start()
}

func (f *fixture) join(member string) *mailbox.Client {
	f.t.Helper()
	invite, err := f.srv.SeedInvite(member, time.Hour)
	if err != nil {
		f.t.Fatal(err)
	}
	token, err := mailbox.Join(context.Background(), f.http.URL, member, invite, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return &mailbox.Client{BaseURL: f.http.URL, Member: member, Token: token}
}

func (f *fixture) raw(method, path, token, body string) (int, map[string]any) {
	f.t.Helper()
	req, err := http.NewRequest(method, f.http.URL+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func TestHealthAndUnknownPaths(t *testing.T) {
	f := newFixture(t)
	status, body := f.raw("GET", "/healthz", "", "")
	if status != 200 || body["ok"] != true || body["service"] != "muse-bridge-mailbox" {
		t.Fatalf("healthz: %d %v", status, body)
	}
	if status, _ := f.raw("GET", "/nope", "", ""); status != 404 {
		t.Fatalf("unknown path: %d", status)
	}
	if status, _ := f.raw("GET", "/join", "", ""); status != 404 {
		t.Fatalf("join wrong method: %d", status)
	}
	alice := f.join("alice")
	if status, body := f.raw("GET", "/send", alice.Token, ""); status != 405 || body["error"] != "method_not_allowed" {
		t.Fatalf("send wrong method: %d %v", status, body)
	}
}

func TestJoinSendInboxAckContract(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alice := f.join("alice")
	bob := f.join("bob")

	// Invite is one-time: reuse fails, wrong invite fails, bad
	// member shape fails.
	invite, err := f.srv.SeedInvite("carol", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mailbox.Join(ctx, f.http.URL, "carol", "wrong", nil); err == nil {
		t.Fatal("wrong invite accepted")
	}
	if _, err := mailbox.Join(ctx, f.http.URL, "carol", invite, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mailbox.Join(ctx, f.http.URL, "carol", invite, nil); err == nil {
		t.Fatal("invite reused")
	}
	if status, _ := f.raw("POST", "/join", "", `{"member":"Bad_Name","invite":"x"}`); status != 400 {
		t.Fatalf("bad member join: %d", status)
	}
	if status, _ := f.raw("POST", "/join", "", `not json`); status != 400 {
		t.Fatalf("bad json join: %d", status)
	}

	// Send + duplicate + conflict.
	dup, err := alice.Send(ctx, "msg-1", "bob", "hello")
	if err != nil || dup {
		t.Fatalf("send: dup=%v err=%v", dup, err)
	}
	dup, err = alice.Send(ctx, "msg-1", "bob", "hello")
	if err != nil || !dup {
		t.Fatalf("duplicate send: dup=%v err=%v", dup, err)
	}
	if _, err := alice.Send(ctx, "msg-1", "bob", "different"); err == nil {
		t.Fatal("id conflict accepted")
	} else if status, body := f.raw("POST", "/send", alice.Token,
		`{"id":"msg-1","to":"bob","body":"different"}`); status != 409 || body["error"] != "id_conflict" {
		t.Fatalf("conflict shape: %d %v", status, body)
	}

	// Inbox: ordered, unacked only; ack idempotent; ack of
	// someone else's mail is 404.
	if _, err := alice.Send(ctx, "msg-2", "bob", "second"); err != nil {
		t.Fatal(err)
	}
	msgs, err := bob.Inbox(ctx)
	if err != nil || len(msgs) != 2 || msgs[0].ID != "msg-1" || msgs[1].ID != "msg-2" ||
		msgs[0].Sender != "alice" || msgs[0].Body != "hello" {
		t.Fatalf("inbox: %+v err=%v", msgs, err)
	}
	if err := alice.Ack(ctx, "msg-1"); err == nil {
		t.Fatal("ack of other's mail accepted")
	}
	if err := bob.Ack(ctx, "msg-1"); err != nil {
		t.Fatal(err)
	}
	if err := bob.Ack(ctx, "msg-1"); err != nil {
		t.Fatalf("ack not idempotent: %v", err)
	}
	msgs, err = bob.Inbox(ctx)
	if err != nil || len(msgs) != 1 || msgs[0].ID != "msg-2" {
		t.Fatalf("inbox after ack: %+v err=%v", msgs, err)
	}
	// Empty inbox is an empty list, not null (Worker shape).
	if err := bob.Ack(ctx, "msg-2"); err != nil {
		t.Fatal(err)
	}
	status, body := f.raw("GET", "/inbox", bob.Token, "")
	if status != 200 {
		t.Fatalf("empty inbox status %d", status)
	}
	if list, ok := body["messages"].([]any); !ok || len(list) != 0 {
		t.Fatalf("empty inbox shape: %v", body)
	}
}

func TestShapeAndSizeLimits(t *testing.T) {
	f := newFixture(t)
	alice := f.join("alice")
	big := strings.Repeat("x", relay.MaxBody)
	if status, _ := f.raw("POST", "/send", alice.Token,
		fmt.Sprintf(`{"id":"big-1","to":"bob","body":%q}`, big)); status != 200 {
		t.Fatalf("max body rejected: %d", status)
	}
	if status, body := f.raw("POST", "/send", alice.Token,
		fmt.Sprintf(`{"id":"big-2","to":"bob","body":%q}`, big+"x")); status != 400 || body["error"] != "bad_message_shape" {
		t.Fatalf("oversize body: %d %v", status, body)
	}
	for _, payload := range []string{
		`{"id":"bad id!","to":"bob","body":"x"}`,
		`{"id":"ok-1","to":"Bad","body":"x"}`,
		`{"id":"ok-1","to":"bob","body":""}`,
		`{"id":"","to":"bob","body":"x"}`,
	} {
		if status, _ := f.raw("POST", "/send", alice.Token, payload); status != 400 {
			t.Fatalf("bad shape %s: %d", payload, status)
		}
	}
	if status, _ := f.raw("POST", "/ack", alice.Token, `{"id":"bad id!"}`); status != 400 {
		t.Fatalf("bad ack id: %d", status)
	}
	if status, _ := f.raw("POST", "/ack", alice.Token, `{"id":"missing-1"}`); status != 404 {
		t.Fatalf("ack missing: %d", status)
	}
}

func TestAuthFailuresAndRateLimit(t *testing.T) {
	f := newFixture(t)
	alice := f.join("alice")
	if status, body := f.raw("GET", "/inbox", "", ""); status != 401 || body["error"] != "unauthenticated" {
		t.Fatalf("no token: %d %v", status, body)
	}
	if status, _ := f.raw("GET", "/inbox", "deadbeef", ""); status != 401 {
		t.Fatalf("bad token: %d", status)
	}
	// Revoked token stops working.
	if err := f.srv.RevokeMember("alice"); err != nil {
		t.Fatal(err)
	}
	if status, _ := f.raw("GET", "/inbox", alice.Token, ""); status != 401 {
		t.Fatalf("revoked token: %d", status)
	}

	// Join rate limit: 10 failures pause joins for that member
	// without consuming the valid invite.
	invite, err := f.srv.SeedInvite("dave", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < relay.JoinFailuresPerMember; i++ {
		f.raw("POST", "/join", "", `{"member":"dave","invite":"guess"}`)
	}
	if status, _ := f.raw("POST", "/join", "",
		fmt.Sprintf(`{"member":"dave","invite":%q}`, invite)); status != 429 {
		t.Fatalf("join rate limit: %d", status)
	}
}

func TestInboxPageLimit100(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alice := f.join("alice")
	bob := f.join("bob")
	for i := 0; i < 105; i++ {
		if _, err := alice.Send(ctx, fmt.Sprintf("m-%03d", i), "bob", "x"); err != nil {
			t.Fatal(err)
		}
	}
	msgs, err := bob.Inbox(ctx)
	if err != nil || len(msgs) != 100 || msgs[0].ID != "m-000" || msgs[99].ID != "m-099" {
		t.Fatalf("page: len=%d err=%v", len(msgs), err)
	}
}

func TestRestartDurability(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alice := f.join("alice")
	bob := f.join("bob")
	if _, err := alice.Send(ctx, "keep-1", "bob", "unacked"); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Send(ctx, "done-1", "bob", "acked"); err != nil {
		t.Fatal(err)
	}
	if err := bob.Ack(ctx, "done-1"); err != nil {
		t.Fatal(err)
	}

	f.restart()
	// Same tokens keep working after restart (hash-only storage).
	alice.BaseURL = f.http.URL
	bob.BaseURL = f.http.URL
	msgs, err := bob.Inbox(ctx)
	if err != nil || len(msgs) != 1 || msgs[0].ID != "keep-1" {
		t.Fatalf("after restart inbox: %+v err=%v", msgs, err)
	}
	// Duplicate send after restart is still a safe duplicate.
	dup, err := alice.Send(ctx, "keep-1", "bob", "unacked")
	if err != nil || !dup {
		t.Fatalf("duplicate after restart: dup=%v err=%v", dup, err)
	}
	msgs, err = bob.Inbox(ctx)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("duplicate created a copy: %+v", msgs)
	}
}

func dialWS(t *testing.T, f *fixture, token string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(f.http.URL, "http") + "/ws"
	header := http.Header{}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func readFrame(t *testing.T, conn *websocket.Conn, timeout time.Duration) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPushDeliversImmediately(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alice := f.join("alice")
	bob := f.join("bob")
	conn := dialWS(t, f, bob.Token)
	defer conn.CloseNow()
	if frame := readFrame(t, conn, 2*time.Second); frame["type"] != "hello" || frame["member"] != "bob" {
		t.Fatalf("hello frame: %v", frame)
	}
	start := time.Now()
	if _, err := alice.Send(ctx, "push-1", "bob", "hi"); err != nil {
		t.Fatal(err)
	}
	// A pending-count hint may race the send; the named mail
	// frame must follow it.
	var frame map[string]any
	for {
		frame = readFrame(t, conn, 2*time.Second)
		if frame["id"] != nil {
			break
		}
	}
	if frame["type"] != "mail" || frame["id"] != "push-1" || frame["sender"] != "alice" {
		t.Fatalf("push frame: %v", frame)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("push took %s, want immediate", elapsed)
	}
	// Duplicate send does not re-push.
	if _, err := alice.Send(ctx, "push-1", "bob", "hi"); err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := conn.Read(rctx); err == nil {
		t.Fatal("duplicate send pushed again")
	}
}

func TestPushPendingOnConnectAndAuth(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alice := f.join("alice")
	bob := f.join("bob")
	if _, err := alice.Send(ctx, "wait-1", "bob", "queued while away"); err != nil {
		t.Fatal(err)
	}
	conn := dialWS(t, f, bob.Token)
	defer conn.CloseNow()
	if frame := readFrame(t, conn, 2*time.Second); frame["type"] != "hello" {
		t.Fatalf("hello: %v", frame)
	}
	frame := readFrame(t, conn, 2*time.Second)
	if frame["type"] != "mail" || frame["pending"] != float64(1) {
		t.Fatalf("pending frame: %v", frame)
	}

	// Unauthenticated upgrade is not accepted before any frame.
	url := "ws" + strings.TrimPrefix(f.http.URL, "http") + "/ws"
	dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(dctx, url, nil)
	if err == nil {
		t.Fatal("unauthenticated ws accepted")
	}
	if resp == nil || resp.StatusCode != 401 {
		t.Fatalf("unauthenticated ws status: %v", resp)
	}
}

func TestRenameMemberKeepsToken(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alice := f.join("alice")
	bob := f.join("bob")
	if _, err := alice.Send(ctx, "r-1", "bob", "before rename"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.RenameMember("bob", "robert"); err != nil {
		t.Fatal(err)
	}
	robert := &mailbox.Client{BaseURL: f.http.URL, Member: "robert", Token: bob.Token}
	msgs, err := robert.Inbox(ctx)
	if err != nil || len(msgs) != 1 || msgs[0].ID != "r-1" {
		t.Fatalf("renamed inbox: %+v err=%v", msgs, err)
	}
	if err := f.srv.RenameMember("robert", "alice"); err == nil {
		t.Fatal("rename onto existing member accepted")
	}
}

func TestRetentionCleanup(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alice := f.join("alice")
	bob := f.join("bob")
	if _, err := alice.Send(ctx, "old-acked", "bob", "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Send(ctx, "old-unacked", "bob", "x"); err != nil {
		t.Fatal(err)
	}
	if err := bob.Ack(ctx, "old-acked"); err != nil {
		t.Fatal(err)
	}
	// Fresh acked mail survives cleanup; unacked always survives.
	if err := f.srv.Cleanup(); err != nil {
		t.Fatal(err)
	}
	msgs, err := bob.Inbox(ctx)
	if err != nil || len(msgs) != 1 || msgs[0].ID != "old-unacked" {
		t.Fatalf("after cleanup: %+v err=%v", msgs, err)
	}
	dup, err := alice.Send(ctx, "old-acked", "bob", "x")
	if err != nil || !dup {
		t.Fatalf("fresh acked copy deleted early: dup=%v err=%v", dup, err)
	}
}

// --- PR #46 review repairs -------------------------------------------

// concurrentStatuses fires n requests at once and tallies the
// status codes. raw() cannot be used from goroutines (t.Fatal),
// so this uses its own client calls.
func (f *fixture) concurrentStatuses(n int, makeReq func(i int) (method, path, token, body string)) map[int]int {
	f.t.Helper()
	statuses := make(chan int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			method, path, token, body := makeReq(i)
			req, err := http.NewRequest(method, f.http.URL+path, strings.NewReader(body))
			if err != nil {
				statuses <- -1
				return
			}
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				statuses <- -1
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			statuses <- resp.StatusCode
		}(i)
	}
	close(start)
	wg.Wait()
	close(statuses)
	tally := map[int]int{}
	for s := range statuses {
		tally[s]++
	}
	return tally
}

func TestConcurrentJoinFailuresAtomic(t *testing.T) {
	f := newFixture(t)
	// 40 parallel guesses for one member: exactly the 10-failure
	// budget is recorded (401), the rest are rate-limited (429).
	// A check-then-record race would let more than 10 through.
	tally := f.concurrentStatuses(40, func(i int) (string, string, string, string) {
		return "POST", "/join", "", `{"member":"dave","invite":"guess"}`
	})
	if tally[401] != relay.JoinFailuresPerMember || tally[429] != 40-relay.JoinFailuresPerMember {
		t.Fatalf("concurrent join tally: %v", tally)
	}
}

func TestJoinFailuresPerIPRotatingNames(t *testing.T) {
	f := newFixture(t)
	// Rotating claimed names must not dodge the join limit: the
	// per-IP budget caps total failed joins from one address.
	tally := f.concurrentStatuses(45, func(i int) (string, string, string, string) {
		return "POST", "/join", "",
			fmt.Sprintf(`{"member":"guess-%02d","invite":"guess"}`, i)
	})
	if tally[401] != relay.JoinFailuresPerIP || tally[429] != 45-relay.JoinFailuresPerIP {
		t.Fatalf("rotating-name join tally: %v", tally)
	}
	// A valid invite from the limited IP is not accepted 429 without
	// being consumed (the check runs before consumption).
	invite, err := f.srv.SeedInvite("erin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := f.raw("POST", "/join", "",
		fmt.Sprintf(`{"member":"erin","invite":%q}`, invite)); status != 429 {
		t.Fatalf("valid join from limited IP: %d, want 429", status)
	}
}

func TestConcurrentAuthFailuresAtomic(t *testing.T) {
	f := newFixture(t)
	tally := f.concurrentStatuses(50, func(i int) (string, string, string, string) {
		return "GET", "/inbox", "deadbeef", ""
	})
	if tally[401] != relay.AuthFailuresPerIP || tally[429] != 50-relay.AuthFailuresPerIP {
		t.Fatalf("concurrent auth tally: %v", tally)
	}
}

func TestConcurrentSendLimitAtomic(t *testing.T) {
	f := newFixture(t)
	alice := f.join("alice")
	f.join("bob")
	// Fill to one below the per-minute cap, then burst: exactly
	// one of the parallel sends may queue.
	for i := 0; i < relay.SendsPerSenderPerMinute-1; i++ {
		if status, _ := f.raw("POST", "/send", alice.Token,
			fmt.Sprintf(`{"id":"fill-%03d","to":"bob","body":"x"}`, i)); status != 200 {
			t.Fatalf("fill send %d: %d", i, status)
		}
	}
	tally := f.concurrentStatuses(20, func(i int) (string, string, string, string) {
		return "POST", "/send", alice.Token,
			fmt.Sprintf(`{"id":"burst-%02d","to":"bob","body":"x"}`, i)
	})
	if tally[200] != 1 || tally[429] != 19 {
		t.Fatalf("concurrent send tally: %v", tally)
	}
}

// expectWSClosed reads until the server closes the socket; a
// timeout (socket still open) fails the test.
func expectWSClosed(t *testing.T, conn *websocket.Conn, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		_, _, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				t.Fatalf("%s: socket still open after 3s", what)
			}
			return
		}
		// Drain any frame racing the close.
	}
}

func TestWSClosedOnRevoke(t *testing.T) {
	f := newFixture(t)
	bob := f.join("bob")
	conn := dialWS(t, f, bob.Token)
	defer conn.CloseNow()
	if frame := readFrame(t, conn, 2*time.Second); frame["type"] != "hello" {
		t.Fatalf("hello: %v", frame)
	}
	if err := f.srv.RevokeMember("bob"); err != nil {
		t.Fatal(err)
	}
	expectWSClosed(t, conn, "revoke")
}

func TestWSClosedOnRename(t *testing.T) {
	f := newFixture(t)
	bob := f.join("bob")
	conn := dialWS(t, f, bob.Token)
	defer conn.CloseNow()
	if frame := readFrame(t, conn, 2*time.Second); frame["type"] != "hello" {
		t.Fatalf("hello: %v", frame)
	}
	if err := f.srv.RenameMember("bob", "robert"); err != nil {
		t.Fatal(err)
	}
	expectWSClosed(t, conn, "rename")
	// The same token reconnects under the new name.
	conn2 := dialWS(t, f, bob.Token)
	defer conn2.CloseNow()
	if frame := readFrame(t, conn2, 2*time.Second); frame["type"] != "hello" || frame["member"] != "robert" {
		t.Fatalf("hello after rename: %v", frame)
	}
}

func TestWSConnectionCaps(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "relay.db")
	srv, err := relay.Open(relay.Options{
		DBPath: dbPath, PingInterval: 50 * time.Millisecond,
		MaxWSPerMember: 2, MaxWSTotal: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()
	defer srv.Close()
	join := func(member string) string {
		invite, err := srv.SeedInvite(member, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		token, err := mailbox.Join(context.Background(), httpSrv.URL, member, invite, nil)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	aliceToken, bobToken := join("alice"), join("bob")
	dial := func(token string) (*websocket.Conn, int) {
		url := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"
		header := http.Header{"Authorization": {"Bearer " + token}}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			if resp != nil {
				return nil, resp.StatusCode
			}
			t.Fatal(err)
		}
		return conn, 101
	}
	// Drain every connection: the client must Read to answer
	// server pings, or the server drops it at the ping timeout
	// (visible under -race load, where this test can run long).
	drain := func(conn *websocket.Conn) {
		go func() {
			for {
				if _, _, err := conn.Read(context.Background()); err != nil {
					return
				}
			}
		}()
	}
	a1, _ := dial(aliceToken)
	defer a1.CloseNow()
	drain(a1)
	a2, _ := dial(aliceToken)
	defer a2.CloseNow()
	drain(a2)
	if conn, status := dial(aliceToken); conn != nil || status != 429 {
		t.Fatalf("third alice conn: conn=%v status=%d, want 429", conn != nil, status)
	}
	b1, _ := dial(bobToken)
	defer b1.CloseNow()
	drain(b1)
	// Total cap (3) now reached: bob's second is not accepted too.
	if conn, status := dial(bobToken); conn != nil || status != 429 {
		t.Fatalf("over-total bob conn: conn=%v status=%d, want 429", conn != nil, status)
	}
	// Freeing a slot lets a new connection in. Wait until the
	// server has actually released the slot (generous deadline:
	// under -race with every package running, close detection
	// can lag seconds) and fail here, not at the dial, if not.
	a1.CloseNow()
	deadline := time.Now().Add(15 * time.Second)
	for srv.Connected("alice") != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.Connected("alice") != 1 {
		t.Fatalf("slot not released: alice connected=%d", srv.Connected("alice"))
	}
	a3, status := dial(aliceToken)
	if a3 == nil {
		t.Fatalf("dial after freeing slot: status %d", status)
	}
	defer a3.CloseNow()
	drain(a3)
}

func TestDBFilePermsEnforced(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "relay.db")
	// A pre-existing world-readable database (e.g. an import)
	// must be tightened by Open, sidecars included.
	if err := os.WriteFile(dbPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0o644); err != nil {
		t.Fatal(err)
	}
	srv, err := relay.Open(relay.Options{DBPath: dbPath, PingInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()
	invite, err := srv.SeedInvite("alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	token, err := mailbox.Join(context.Background(), httpSrv.URL, "alice", invite, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPerms := func(what string) {
		t.Helper()
		for _, suffix := range []string{"", "-wal", "-shm"} {
			info, err := os.Stat(dbPath + suffix)
			if err != nil {
				t.Fatalf("%s: stat %s: %v", what, suffix, err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("%s: %s mode %o, want 600", what, suffix, info.Mode().Perm())
			}
		}
	}
	checkPerms("after open+join")
	// Widen the WAL behind the relay's back; the next
	// authenticated request re-tightens it.
	if err := os.Chmod(dbPath+"-wal", 0o644); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", httpSrv.URL+"/inbox", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	checkPerms("after authenticated request")
}

func TestHealthzChecksDB(t *testing.T) {
	f := newFixture(t)
	if status, _ := f.raw("GET", "/healthz", "", ""); status != 200 {
		t.Fatalf("healthz before close: %d", status)
	}
	if err := f.srv.Close(); err != nil {
		t.Fatal(err)
	}
	status, body := f.raw("GET", "/healthz", "", "")
	if status != 503 || body["ok"] != false {
		t.Fatalf("healthz with dead db: %d %v, want 503 ok=false", status, body)
	}
}

func TestSeedInviteReplacesPriorAndRevokeDeletesInvites(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	first, err := f.srv.SeedInvite("alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.srv.SeedInvite("alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mailbox.Join(ctx, f.http.URL, "alice", first, nil); err == nil {
		t.Fatal("superseded invite accepted")
	}
	token, err := mailbox.Join(ctx, f.http.URL, "alice", second, nil)
	if err != nil {
		t.Fatal(err)
	}
	// An invite seeded before revocation must not resurrect the
	// member afterwards.
	pending, err := f.srv.SeedInvite("alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.srv.RevokeMember("alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mailbox.Join(ctx, f.http.URL, "alice", pending, nil); err == nil {
		t.Fatal("pre-revoke invite resurrected revoked member")
	}
	if status, _ := f.raw("GET", "/inbox", token, ""); status != 401 {
		t.Fatalf("revoked token after invite attempts: %d", status)
	}
}
