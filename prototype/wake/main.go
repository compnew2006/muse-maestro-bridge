// Command wake is a THROWAWAY prototype for Task 1 (the double gate) of
// the Muse–Muse bridge. It is not production code and must not grow into
// it; the real client/maestro land in internal/ after the gate verdicts.
//
// What it proves locally, on one account, with Go stdlib only:
//
//   - a small HTTP server accepts a message only with a one-time token
//     generated locally at startup (only its SHA-256 hash is kept, in
//     memory; the token itself is printed once and never written to disk
//     or git), and the token is consumed by the first successful POST;
//   - accepted messages are appended to a durable on-disk queue
//     (queue.jsonl, fsynced) keyed by a client-supplied idempotency ID,
//     so a duplicate POST never enqueues twice and a server restart
//     loses nothing;
//   - a watcher polls the queue and writes one visible receipt file per
//     message (receipts/<id>.json) with send→receipt latency; restarting
//     the watcher delivers what was missed and never writes a second
//     receipt for the same ID.
//
// What it does NOT prove: waking a live Muse agent. The watcher stands
// in for the wake mechanism (candidate: a Muse hook polling the queue,
// minimum interval 5s — see NOTES.md). No Muse turn is started by this
// program, and no second account is involved.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Message is one queued prototype message. ID is the idempotency key.
type Message struct {
	ID         string `json:"id"`
	Body       string `json:"body"`
	SentAtNano int64  `json:"sent_at_unix_nano"`     // client send time
	QueuedAt   string `json:"queued_at_rfc3339nano"` // server receive time
}

// Receipt is the visible proof a message was picked up exactly once.
type Receipt struct {
	ID         string  `json:"id"`
	Body       string  `json:"body"`
	SentAt     string  `json:"sent_at_rfc3339nano"`
	ReceiptAt  string  `json:"receipt_at_rfc3339nano"`
	LatencyMS  float64 `json:"latency_ms"`
	WatcherPID int     `json:"watcher_pid"`
}

// store is the durable queue: an append-only JSONL file plus a receipts
// directory. Reopening a store on the same directory is a "restart".
type store struct {
	dir string
	mu  sync.Mutex
	ids map[string]bool
}

func openStore(dir string) (*store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "receipts"), 0o700); err != nil {
		return nil, err
	}
	s := &store{dir: dir, ids: map[string]bool{}}
	msgs, err := s.load()
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		s.ids[m.ID] = true
	}
	return s, nil
}

func (s *store) queuePath() string { return filepath.Join(s.dir, "queue.jsonl") }

func (s *store) load() ([]Message, error) {
	f, err := os.Open(s.queuePath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Message
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m Message
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			return nil, fmt.Errorf("corrupt queue line: %w", err)
		}
		out = append(out, m)
	}
	return out, sc.Err()
}

// enqueue appends m unless its ID is already queued. It reports whether
// the message was a duplicate. The append is fsynced before returning,
// so an accepted message survives a process kill.
func (s *store) enqueue(m Message) (duplicate bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids[m.ID] {
		return true, nil
	}
	f, err := os.OpenFile(s.queuePath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	line, err := json.Marshal(m)
	if err != nil {
		f.Close()
		return false, err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return false, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	s.ids[m.ID] = true
	return false, nil
}

// writeReceipt writes the receipt for m exactly once: O_EXCL creation
// makes a second watcher run (or a restarted one) a no-op for that ID.
func (s *store) writeReceipt(m Message, now time.Time) (written bool, err error) {
	r := Receipt{
		ID:         m.ID,
		Body:       m.Body,
		SentAt:     time.Unix(0, m.SentAtNano).UTC().Format(time.RFC3339Nano),
		ReceiptAt:  now.UTC().Format(time.RFC3339Nano),
		LatencyMS:  float64(now.UnixNano()-m.SentAtNano) / 1e6,
		WatcherPID: os.Getpid(),
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return false, err
	}
	path := filepath.Join(s.dir, "receipts", m.ID+".json")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if os.IsExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		return false, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return false, err
	}
	return true, f.Close()
}

// drainOnce delivers every queued message that has no receipt yet and
// returns the IDs newly receipted, in queue order.
func (s *store) drainOnce(now time.Time) ([]string, error) {
	msgs, err := s.load()
	if err != nil {
		return nil, err
	}
	var done []string
	for _, m := range msgs {
		written, err := s.writeReceipt(m, now)
		if err != nil {
			return done, err
		}
		if written {
			done = append(done, m.ID)
		}
	}
	return done, nil
}

// server accepts messages over local HTTP behind a one-time token.
type server struct {
	st        *store
	mu        sync.Mutex
	tokenHash [sha256.Size]byte
	tokenUsed bool
}

// newServer generates a fresh one-time token. Only its hash is retained;
// the caller prints the token once for the operator to use immediately.
func newServer(st *store) (*server, string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	token := hex.EncodeToString(raw)
	return &server{st: st, tokenHash: sha256.Sum256([]byte(token))}, token, nil
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("POST /msg", s.handleMsg)
	return mux
}

func (s *server) handleMsg(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID         string `json:"id"`
		Body       string `json:"body"`
		SentAtNano int64  `json:"sent_at_unix_nano"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.ID == "" || strings.ContainsAny(req.ID, "/\\") || req.Body == "" {
		http.Error(w, "id and body required; id must be a plain name", http.StatusBadRequest)
		return
	}

	// Authenticate before touching the queue. A wrong token does not
	// consume the one-time token; a correct one is consumed even if the
	// message turns out to be a duplicate (the invite was spent).
	s.mu.Lock()
	presented := sha256.Sum256([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")))
	ok := !s.tokenUsed && subtle.ConstantTimeCompare(presented[:], s.tokenHash[:]) == 1
	if ok {
		s.tokenUsed = true
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unauthorized (bad or already-used one-time token)", http.StatusUnauthorized)
		return
	}

	if req.SentAtNano == 0 {
		req.SentAtNano = time.Now().UnixNano()
	}
	dup, err := s.st.enqueue(Message{
		ID:         req.ID,
		Body:       req.Body,
		SentAtNano: req.SentAtNano,
		QueuedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		http.Error(w, "queue write failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "queued": !dup, "duplicate": dup})
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "watch":
		err = cmdWatch(os.Args[2:])
	case "send":
		err = cmdSend(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "wake:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage (throwaway Task 1 prototype):
  wake serve [-addr 127.0.0.1:8791] [-dir ./state]
  wake watch [-dir ./state] [-interval 200ms] [-once]
  wake send  [-addr 127.0.0.1:8791] -id ID -body TEXT   (token via WAKE_TOKEN env)`)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8791", "listen address (loopback only in this prototype)")
	dir := fs.String("dir", "./state", "state directory (queue + receipts)")
	fs.Parse(args)

	st, err := openStore(*dir)
	if err != nil {
		return err
	}
	srv, token, err := newServer(st)
	if err != nil {
		return err
	}
	// The one-time token exists only here and in the operator's hands.
	// It is never written to disk; restarting serve mints a new one.
	fmt.Printf("listening on http://%s  state=%s\n", *addr, *dir)
	fmt.Printf("one-time token (use once, then restart serve for a new one): %s\n", token)
	return http.ListenAndServe(*addr, srv.handler())
}

func cmdWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	dir := fs.String("dir", "./state", "state directory (queue + receipts)")
	interval := fs.Duration("interval", 200*time.Millisecond, "poll interval (a real Muse hook polls no faster than 5s)")
	once := fs.Bool("once", false, "drain once and exit")
	fs.Parse(args)

	st, err := openStore(*dir)
	if err != nil {
		return err
	}
	for {
		done, err := st.drainOnce(time.Now())
		if err != nil {
			return err
		}
		sort.Strings(done)
		for _, id := range done {
			fmt.Printf("receipt written: %s/receipts/%s.json\n", *dir, id)
		}
		if *once {
			return nil
		}
		time.Sleep(*interval)
	}
}

func cmdSend(args []string) error {
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8791", "server address")
	id := fs.String("id", "", "idempotency ID (required)")
	body := fs.String("body", "", "message body (required)")
	fs.Parse(args)
	if *id == "" || *body == "" {
		return fmt.Errorf("-id and -body are required")
	}
	token := os.Getenv("WAKE_TOKEN")
	if token == "" {
		return fmt.Errorf("WAKE_TOKEN env is required (the one-time token printed by serve)")
	}
	payload, _ := json.Marshal(map[string]any{
		"id": *id, "body": *body, "sent_at_unix_nano": time.Now().UnixNano(),
	})
	req, err := http.NewRequest(http.MethodPost, "http://"+*addr+"/msg", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	fmt.Printf("HTTP %d %s", resp.StatusCode, out)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("send rejected")
	}
	return nil
}
