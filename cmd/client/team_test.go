package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/teamboard"
)

// `client team` asks the maestro for the board and prints the
// newest one received; after the answer arrives and is polled,
// `client team --show` prints teammates with their current tasks,
// sensitive work as a plain marker.
func TestClientTeamCLI(t *testing.T) {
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
		"CLIENT_DB":             filepath.Join(dir, "client.db"),
		"CLIENT_IDENTITY":       filepath.Join(dir, "identity.json"),
		"CLIENT_TOKEN_FILE":     filepath.Join(dir, "mailbox.token"),
		"CLIENT_MAILBOX_URL":    server.URL,
		"CLIENT_MAILBOX_INVITE": "mailbox-invite",
		"CLIENT_INVITE":         "protocol-invite-secret",
	}
	run := func(args ...string) (string, string, int) {
		var stdout, stderr bytes.Buffer
		code := runContext(context.Background(), args, &stdout, &stderr,
			func(key string) string { return env[key] })
		return stdout.String(), stderr.String(), code
	}
	if _, errOut, code := run("init", "--member", "worker-a", "--role", "worker",
		"--skill", protocol.CurrentSkillVersion,
		"--maestro-identity-file", maestroFile,
		"--maestro-fingerprint", maestro.Fingerprint()); code != 0 {
		t.Fatalf("init code=%d stderr=%s", code, errOut)
	}
	if _, errOut, code := run("join-mailbox"); code != 0 {
		t.Fatalf("join-mailbox code=%d stderr=%s", code, errOut)
	}
	if _, errOut, code := run("join"); code != 0 {
		t.Fatalf("join code=%d stderr=%s", code, errOut)
	}

	out, errOut, code := run("team")
	if code != 0 || !strings.Contains(out, "team.board_request to maestro") ||
		!strings.Contains(out, "no team board received yet") {
		t.Fatalf("team code=%d out=%s stderr=%s", code, out, errOut)
	}

	// The maestro's answer arrives at the relay; poll, then show.
	identityRaw, err := os.ReadFile(env["CLIENT_IDENTITY"])
	if err != nil {
		t.Fatal(err)
	}
	workerID, err := protocol.ImportIdentity(identityRaw)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Add(-time.Hour)
	payload, err := teamboard.MarshalBoard(teamboard.Board{
		GeneratedAt:    time.Now().UTC(),
		OmittedMembers: 1,
		Members: []teamboard.Member{
			{Name: "worker-a", Role: protocol.RoleWorker, Presence: teamboard.PresencePresent},
			{Name: "reviewer-a", Role: protocol.RoleReviewer, Presence: teamboard.PresencePresent,
				OmittedTasks: 2,
				CurrentTasks: []teamboard.CurrentTask{
					{TaskID: "task-1", Title: "Review pricing", State: "awaiting_review", StartedAt: &started, Reviewing: true},
					{State: "running", StartedAt: &started, Sensitive: true},
				}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	boardEnv, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "m-board-1", IdempotencyKey: "m-board-1", From: "maestro", To: "worker-a",
		Type: protocol.MessageTeamBoard, Scope: protocol.ScopePrivate,
		Payload: payload, SentAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := boardEnv.Seal(maestro, workerID.Public()); err != nil {
		t.Fatal(err)
	}
	wire, _ := protocol.Encode(boardEnv)
	r.mu.Lock()
	r.messages["maestro.board"] = &relayMessage{"maestro", "worker-a", string(wire), false}
	r.order = append(r.order, "maestro.board")
	r.mu.Unlock()

	if out, errOut, code := run("poll"); code != 0 || !strings.Contains(out, "accepted=1") {
		t.Fatalf("poll code=%d out=%s stderr=%s", code, out, errOut)
	}
	out, errOut, code = run("team", "--show")
	if code != 0 {
		t.Fatalf("team --show code=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{
		"team board generated", "reviewer-a role=reviewer presence=present",
		`reviewing task: task-1 "Review pricing" state=awaiting_review`,
		"current task: sensitive work (details stay with the member)",
		"+2 more current task(s) not shown (board size limit)",
		"+1 more member(s) not shown (board size limit)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("team --show output lacks %q:\n%s", want, out)
		}
	}
}
