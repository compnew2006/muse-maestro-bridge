package bridgemcp_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wakilmesh/internal/client"
	"wakilmesh/internal/maestro"
	bridgemcp "wakilmesh/internal/mcp"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
	"wakilmesh/internal/teamboard"
)

// teamRelay is a minimal mailbox that can also deliver a seeded
// maestro message to the member's inbox.
type teamRelay struct {
	mu    sync.Mutex
	inbox []relayMessage
	acked map[string]bool
	sent  []relayMessage
}

func (r *teamRelay) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/join", func(w http.ResponseWriter, req *http.Request) {
		var body struct{ Member, Invite string }
		json.NewDecoder(req.Body).Decode(&body)
		json.NewEncoder(w).Encode(map[string]string{"member": body.Member, "token": "token-" + body.Member})
	})
	mux.HandleFunc("/send", func(w http.ResponseWriter, req *http.Request) {
		sender := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		var body struct{ ID, To, Body string }
		json.NewDecoder(req.Body).Decode(&body)
		r.mu.Lock()
		r.sent = append(r.sent, relayMessage{body.ID, sender, body.To, body.Body})
		r.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"id": body.ID, "queued": true})
	})
	mux.HandleFunc("/inbox", func(w http.ResponseWriter, req *http.Request) {
		member := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer token-")
		r.mu.Lock()
		defer r.mu.Unlock()
		type msg struct {
			ID        string `json:"id"`
			Sender    string `json:"sender"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
		}
		out := []msg{}
		for _, m := range r.inbox {
			if m.To == member && !r.acked[m.ID] {
				out = append(out, msg{m.ID, m.Sender, m.Body, t0.Format(time.RFC3339)})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"member": member, "messages": out})
	})
	mux.HandleFunc("/ack", func(w http.ResponseWriter, req *http.Request) {
		var body struct{ ID string }
		json.NewDecoder(req.Body).Decode(&body)
		r.mu.Lock()
		if r.acked == nil {
			r.acked = map[string]bool{}
		}
		r.acked[body.ID] = true
		r.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"acked": true})
	})
	return mux
}

// Member team_status includes the team board: it requests a fresh
// board and shows the newest received — teammates with roles,
// presence, and current tasks, sensitive work as a marker only.
func TestMemberTeamStatusIncludesTeamBoard(t *testing.T) {
	relay := &teamRelay{}
	server := httptest.NewServer(relay.handler())
	t.Cleanup(server.Close)
	maestroID := mustIdentity(t, "maestro", protocol.RoleMaestro)
	dir := t.TempDir()
	c, err := client.Init(client.InitOptions{
		DBPath: filepath.Join(dir, "client.db"), IdentityPath: filepath.Join(dir, "identity.json"),
		TokenPath: filepath.Join(dir, "mailbox.token"), Member: "worker-a",
		Role: protocol.RoleWorker, SkillVersion: protocol.CurrentSkillVersion,
		MailboxURL: server.URL, Maestro: maestroID.Public(),
		MaestroFingerprint: maestroID.Fingerprint(),
		Now:                func() time.Time { return t0 },
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ctx := context.Background()
	if err := c.JoinMailbox(ctx, "invite-worker-a"); err != nil {
		t.Fatal(err)
	}
	if err := c.Join(ctx, "protocol-invite-secret"); err != nil {
		t.Fatal(err)
	}
	bridge := bridgemcp.NewMemberBridge(c)

	// Before any board arrives: a fresh board is requested and
	// the note says so honestly.
	out, err := bridge.TeamStatus(ctx, bridgemcp.TeamStatusInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !out.BoardRequested || out.BoardGeneratedAt != "" ||
		!strings.Contains(out.Note, "no team board received yet") {
		t.Fatalf("team_status before board: %+v", out)
	}
	outbound, err := c.Outbound(50)
	if err != nil {
		t.Fatal(err)
	}
	requested := false
	for _, item := range outbound {
		if item.Type == protocol.MessageTeamBoardRequest && item.To == "maestro" {
			requested = true
		}
	}
	if !requested {
		t.Fatalf("no team.board_request queued: %+v", outbound)
	}

	// A board arrives; the next team_status shows the team.
	// Seal to worker-a under its own public identity, imported
	// from the identity file the client wrote.
	raw, err := os.ReadFile(filepath.Join(dir, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	workerID, err := protocol.ImportIdentity(raw)
	if err != nil {
		t.Fatal(err)
	}
	workerPub := workerID.Public()
	started := t0.Add(-time.Hour)
	payload, err := teamboard.MarshalBoard(teamboard.Board{
		GeneratedAt:    t0,
		OmittedMembers: 2,
		Members: []teamboard.Member{
			{Name: "worker-a", Role: protocol.RoleWorker, Presence: teamboard.PresencePresent},
			{Name: "reviewer-a", Role: protocol.RoleReviewer, Presence: teamboard.PresencePresent,
				OmittedTasks: 1,
				CurrentTasks: []teamboard.CurrentTask{
					{TaskID: "task-1", Title: "Review pricing", State: "awaiting_review", StartedAt: &started, Reviewing: true},
					{State: "running", StartedAt: &started, Sensitive: true},
				}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "m-board-1", IdempotencyKey: "m-board-1", From: "maestro", To: "worker-a",
		Type: protocol.MessageTeamBoard, Scope: protocol.ScopePrivate,
		Payload: payload, SentAt: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Seal(maestroID, workerPub); err != nil {
		t.Fatal(err)
	}
	wire, _ := protocol.Encode(env)
	relay.mu.Lock()
	relay.inbox = append(relay.inbox, relayMessage{"maestro.board", "maestro", "worker-a", string(wire)})
	relay.mu.Unlock()
	if _, err := c.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}

	out, err = bridge.TeamStatus(ctx, bridgemcp.TeamStatusInput{})
	if err != nil {
		t.Fatal(err)
	}
	// Board rows (worker-a, reviewer-a) plus the pinned maestro
	// peer the board does not list: pinned peers are merged, not
	// dropped once a board exists. The board is seconds old
	// (generated at the client clock), so no fresh board is
	// re-requested and the note says so instead of claiming one.
	if out.BoardGeneratedAt == "" || len(out.Members) != 3 || out.OmittedMembers != 2 {
		t.Fatalf("team_status with board: %+v", out)
	}
	if out.BoardRequested || !strings.Contains(out.Note, "coalesced") ||
		strings.Contains(out.Note, "A fresh board was requested") {
		t.Fatalf("coalesced team_status note/requested dishonest: requested=%v note=%q",
			out.BoardRequested, out.Note)
	}
	maestroPeer := false
	for _, member := range out.Members {
		if member.Name == "maestro" && !member.Confirmed {
			maestroPeer = true
		}
	}
	if !maestroPeer {
		t.Fatalf("pinned maestro peer dropped once board exists: %+v", out.Members)
	}
	var reviewer *bridgemcp.MemberStatus
	for i := range out.Members {
		if out.Members[i].Name == "reviewer-a" {
			reviewer = &out.Members[i]
		}
	}
	if reviewer == nil || reviewer.Role != "reviewer" ||
		reviewer.Presence != "present" || !reviewer.Confirmed ||
		reviewer.OmittedTasks != 1 ||
		len(reviewer.CurrentTasks) != 2 ||
		reviewer.CurrentTasks[0].Title != "Review pricing" ||
		!reviewer.CurrentTasks[0].Reviewing ||
		!reviewer.CurrentTasks[1].Sensitive ||
		reviewer.CurrentTasks[1].Title != "" || reviewer.CurrentTasks[1].TaskID != "" {
		t.Fatalf("reviewer board row: %+v", reviewer)
	}
}

// Maestro team_status carries the same presence/current-task rows
// members see on the board, alongside the full task record.
func TestMaestroTeamStatusIncludesBoardRows(t *testing.T) {
	f := newMaestroFixture(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, maestro.AssignTaskParams{
		TaskID: "task-1", Member: "reviewer-a",
		Assign: task.Assign{
			Title: "Review pricing", Goal: "g", ScopeOfWork: "s",
			Sensitivity: task.SensitivityNormal, ClassificationReason: "routine",
			SideEffectClass: task.SideEffectRepeatable, Deliverable: "d",
		},
	}); err != nil {
		t.Fatal(err)
	}
	out, err := bridgemcp.NewMaestroBridge(f.svc).TeamStatus(ctx, bridgemcp.TeamStatusInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.BoardGeneratedAt == "" {
		t.Fatalf("maestro team_status has no board stamp: %+v", out)
	}
	found := false
	for _, member := range out.Members {
		if member.Name == "reviewer-a" && member.Presence != "" &&
			len(member.CurrentTasks) == 1 &&
			member.CurrentTasks[0].Title == "Review pricing" {
			found = true
		}
	}
	if !found {
		t.Fatalf("reviewer board row missing: %+v", out.Members)
	}
}
