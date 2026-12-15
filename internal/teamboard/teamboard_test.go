package teamboard

import (
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
)

var boardTime = time.Date(2026, 12, 15, 10, 30, 0, 0, time.UTC)

func sampleBoard() Board {
	started := boardTime.Add(-time.Hour)
	return Board{
		GeneratedAt: boardTime,
		Members: []Member{
			{Name: "maestro", Role: protocol.RoleMaestro, Presence: PresencePresent},
			{Name: "worker-a", Role: protocol.RoleWorker, Presence: PresencePresent,
				CurrentTasks: []CurrentTask{
					{TaskID: "task-1", Title: "Fix pricing", State: "running", StartedAt: &started},
					{State: "awaiting_owner_approval", StartedAt: &started, Sensitive: true},
				}},
			{Name: "reviewer-a", Role: protocol.RoleReviewer, Presence: PresenceStale},
		},
	}
}

func TestBoardRoundTrip(t *testing.T) {
	payload, err := MarshalBoard(sampleBoard())
	if err != nil {
		t.Fatal(err)
	}
	board, err := ParseBoard(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Members) != 3 || board.Members[1].CurrentTasks[0].Title != "Fix pricing" {
		t.Fatalf("board = %+v", board)
	}
	if board.Members[0].CurrentTasks == nil {
		t.Fatal("empty current_tasks not normalised to a list")
	}
	if err := ValidatePayload(protocol.MessageTeamBoard, payload); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePayload(protocol.MessageTeamBoardRequest, MarshalRequest()); err != nil {
		t.Fatal(err)
	}
	// Other types belong to their own schemas and pass.
	if err := ValidatePayload(protocol.MessageEscalate, []byte(`{"anything":true}`)); err != nil {
		t.Fatal(err)
	}
}

// The sensitive rule is structural: a sensitive row with a title
// or id is invalid, and a normal row without them is invalid, so
// a board cannot half-hide a task or leak one by accident.
func TestBoardSensitiveRule(t *testing.T) {
	leaky := sampleBoard()
	leaky.Members[1].CurrentTasks[1].Title = "Secret title"
	if _, err := MarshalBoard(leaky); err == nil {
		t.Fatal("sensitive task with title marshalled")
	}
	leaky = sampleBoard()
	leaky.Members[1].CurrentTasks[1].TaskID = "secret-task-id"
	if _, err := MarshalBoard(leaky); err == nil {
		t.Fatal("sensitive task with task id marshalled")
	}
	bare := sampleBoard()
	bare.Members[1].CurrentTasks[0].Title = ""
	if _, err := MarshalBoard(bare); err == nil {
		t.Fatal("normal task without title marshalled")
	}
	// Unknown fields are rejected: there is no field a result,
	// evidence, or fingerprint could hide in.
	payload, err := MarshalBoard(sampleBoard())
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"result", "evidence", "fingerprint", "classification"} {
		if strings.Contains(string(payload), banned) {
			t.Fatalf("board payload contains %q: %s", banned, payload)
		}
	}
	withResult := strings.Replace(string(payload), `"generated_at"`,
		`"result":"done","generated_at"`, 1)
	if _, err := ParseBoard([]byte(withResult)); err == nil {
		t.Fatal("board with unknown result field parsed")
	}
}

func TestRequestIsEmptyObjectOnly(t *testing.T) {
	if _, err := ParseRequest([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{``, `{"member":"worker-a"}`, `{} {}`, `[]`, `{"scope":"all"}`} {
		if _, err := ParseRequest([]byte(bad)); err == nil {
			t.Fatalf("request %q parsed", bad)
		}
	}
}

func TestBoardRejectsBadShapes(t *testing.T) {
	cases := map[string]func(*Board){
		"no generated_at": func(b *Board) { b.GeneratedAt = time.Time{} },
		"bad member name": func(b *Board) { b.Members[1].Name = "Worker A" },
		"duplicate member": func(b *Board) {
			b.Members = append(b.Members, b.Members[1])
		},
		"unknown role":     func(b *Board) { b.Members[1].Role = "boss" },
		"unknown presence": func(b *Board) { b.Members[1].Presence = "around" },
		"empty state":      func(b *Board) { b.Members[1].CurrentTasks[0].State = "" },
		"state with space": func(b *Board) { b.Members[1].CurrentTasks[0].State = "in progress" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			board := sampleBoard()
			mutate(&board)
			if err := board.Validate(); err == nil {
				t.Fatal("Validate succeeded, want error")
			}
		})
	}
}
