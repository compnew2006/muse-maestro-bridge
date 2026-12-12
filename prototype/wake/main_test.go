package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func post(t *testing.T, url, token string, payload map[string]any) (int, map[string]any) {
	t.Helper()
	data, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, url+"/msg", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func newTestServer(t *testing.T, dir string) (*httptest.Server, string, *store) {
	t.Helper()
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv, token, err := newServer(st)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.handler())
	t.Cleanup(ts.Close)
	return ts, token, st
}

func TestWrongTokenRejectedAndDoesNotConsume(t *testing.T) {
	ts, token, _ := newTestServer(t, t.TempDir())
	msg := map[string]any{"id": "m1", "body": "hello", "sent_at_unix_nano": time.Now().UnixNano()}

	if code, _ := post(t, ts.URL, "wrong-token", msg); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: got HTTP %d, want 401", code)
	}
	if code, _ := post(t, ts.URL, "", msg); code != http.StatusUnauthorized {
		t.Fatalf("no token: got HTTP %d, want 401", code)
	}
	// The real one-time token still works after failed attempts.
	if code, out := post(t, ts.URL, token, msg); code != http.StatusOK || out["queued"] != true {
		t.Fatalf("valid token after failures: got HTTP %d %v, want 200 queued", code, out)
	}
}

func TestOneTimeTokenConsumedAfterFirstSuccess(t *testing.T) {
	ts, token, _ := newTestServer(t, t.TempDir())
	msg := map[string]any{"id": "m1", "body": "hello", "sent_at_unix_nano": time.Now().UnixNano()}

	if code, _ := post(t, ts.URL, token, msg); code != http.StatusOK {
		t.Fatalf("first use: got HTTP %d, want 200", code)
	}
	msg2 := map[string]any{"id": "m2", "body": "again", "sent_at_unix_nano": time.Now().UnixNano()}
	if code, _ := post(t, ts.URL, token, msg2); code != http.StatusUnauthorized {
		t.Fatalf("token reuse: got HTTP %d, want 401", code)
	}
}

func TestDuplicateIDNeverEnqueuesTwice(t *testing.T) {
	dir := t.TempDir()
	ts, token, st := newTestServer(t, dir)
	msg := map[string]any{"id": "dup-1", "body": "once", "sent_at_unix_nano": time.Now().UnixNano()}
	if code, _ := post(t, ts.URL, token, msg); code != http.StatusOK {
		t.Fatalf("first post: HTTP %d", code)
	}

	// A fresh server (new one-time token) on the same state dir is a
	// restart: the same ID must be recognised as a duplicate.
	ts2, token2, _ := newTestServer(t, dir)
	code, out := post(t, ts2.URL, token2, msg)
	if code != http.StatusOK || out["duplicate"] != true || out["queued"] != false {
		t.Fatalf("duplicate after restart: got HTTP %d %v", code, out)
	}
	msgs, err := st.load()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("queue holds %d messages, want exactly 1", len(msgs))
	}
}

func TestQueueSurvivesRestartAndReceiptWrittenOnce(t *testing.T) {
	dir := t.TempDir()
	ts, token, _ := newTestServer(t, dir)
	sent := time.Now()
	msg := map[string]any{"id": "keep-1", "body": "do not lose me", "sent_at_unix_nano": sent.UnixNano()}
	if code, _ := post(t, ts.URL, token, msg); code != http.StatusOK {
		t.Fatalf("post: HTTP %d", code)
	}
	ts.Close() // server dies before any watcher ran

	// Watcher starts after the restart: message is delivered.
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	done, err := st.drainOnce(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 1 || done[0] != "keep-1" {
		t.Fatalf("first drain delivered %v, want [keep-1]", done)
	}

	// Receipt carries send→receipt latency.
	data, err := os.ReadFile(filepath.Join(dir, "receipts", "keep-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r Receipt
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	if r.ID != "keep-1" || r.Body != "do not lose me" || r.LatencyMS < 0 {
		t.Fatalf("bad receipt: %+v", r)
	}

	// Watcher restarts and drains again: no second delivery, receipt
	// file byte-identical.
	st2, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	done, err = st2.drainOnce(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 0 {
		t.Fatalf("second drain redelivered %v, want none", done)
	}
	again, err := os.ReadFile(filepath.Join(dir, "receipts", "keep-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, again) {
		t.Fatal("receipt changed across watcher restart")
	}
}

func TestBadIDRejected(t *testing.T) {
	ts, token, _ := newTestServer(t, t.TempDir())
	msg := map[string]any{"id": "../escape", "body": "x", "sent_at_unix_nano": time.Now().UnixNano()}
	if code, _ := post(t, ts.URL, token, msg); code != http.StatusBadRequest {
		t.Fatalf("path-like id: got HTTP %d, want 400", code)
	}
}
