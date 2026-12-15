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

// The caps are sized to the sealed envelope, and the byte budget
// is the hard guarantee: a fully maxed board (every cap at its
// limit) marshals inside MaxBoardBytes, while a board whose
// titles JSON-escape sixfold past the budget is rejected at
// validate/marshal/parse instead of failing later at the seal.
func TestBoardCapsFitSealedEnvelope(t *testing.T) {
	started := boardTime.Add(-time.Hour)
	maxed := Board{GeneratedAt: boardTime}
	for i := 0; i < MaxMembers; i++ {
		member := Member{
			Name:     "member-" + strings.Repeat("a", 50) + string(rune('a'+i%26)) + string(rune('0'+i/26)),
			Role:     protocol.RoleWorker,
			Presence: PresencePresent,
		}
		for j := 0; j < MaxTasksPerMember; j++ {
			member.CurrentTasks = append(member.CurrentTasks, CurrentTask{
				TaskID:    strings.Repeat("t", MaxTaskIDBytes-1) + string(rune('0'+j)),
				Title:     strings.Repeat("x", MaxTitleBytes),
				State:     strings.Repeat("s", MaxStateBytes),
				StartedAt: &started,
			})
		}
		maxed.Members = append(maxed.Members, member)
	}
	payload, err := MarshalBoard(maxed)
	if err != nil {
		t.Fatalf("maxed board does not marshal: %v", err)
	}
	if len(payload) > MaxBoardBytes {
		t.Fatalf("maxed board is %d bytes, budget %d", len(payload), MaxBoardBytes)
	}
	if _, err := ParseBoard(payload); err != nil {
		t.Fatalf("maxed board does not parse: %v", err)
	}

	// Same shape, titles that escape sixfold: over budget, and
	// every entry point says so.
	escaped := maxed
	escaped.Members = append([]Member(nil), maxed.Members...)
	for i := range escaped.Members {
		escaped.Members[i].CurrentTasks = append([]CurrentTask(nil), maxed.Members[i].CurrentTasks...)
		for j := range escaped.Members[i].CurrentTasks {
			escaped.Members[i].CurrentTasks[j].Title = strings.Repeat("<", MaxTitleBytes)
		}
	}
	if size, err := escaped.EncodedLen(); err != nil || size <= MaxBoardBytes {
		t.Fatalf("escaped board EncodedLen = %d err=%v, want over %d", size, err, MaxBoardBytes)
	}
	if err := escaped.Validate(); err == nil {
		t.Fatal("over-budget board validated")
	}
	if _, err := MarshalBoard(escaped); err == nil {
		t.Fatal("over-budget board marshalled")
	}
	if _, err := ParseBoard([]byte(strings.Repeat(" ", MaxBoardBytes+1))); err == nil {
		t.Fatal("over-budget payload parsed")
	}
}

// Omitted counts and the withheld/reviewing markers round-trip,
// and their invalid shapes are rejected: negative counts, a
// withheld row carrying details, sensitive+withheld together.
func TestBoardOmittedWithheldReviewing(t *testing.T) {
	started := boardTime.Add(-time.Hour)
	board := sampleBoard()
	board.OmittedMembers = 3
	board.Members[1].OmittedTasks = 2
	board.Members[2].CurrentTasks = []CurrentTask{
		{State: "awaiting_review", StartedAt: &started, Withheld: true, Reviewing: true},
		{State: "awaiting_review", StartedAt: &started, Sensitive: true, Reviewing: true},
	}
	payload, err := MarshalBoard(board)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseBoard(payload)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.OmittedMembers != 3 || parsed.Members[1].OmittedTasks != 2 ||
		!parsed.Members[2].CurrentTasks[0].Withheld ||
		!parsed.Members[2].CurrentTasks[0].Reviewing ||
		!parsed.Members[2].CurrentTasks[1].Sensitive {
		t.Fatalf("parsed board = %+v", parsed)
	}
	for name, mutate := range map[string]func(*Board){
		"negative omitted members": func(b *Board) { b.OmittedMembers = -1 },
		"negative omitted tasks":   func(b *Board) { b.Members[1].OmittedTasks = -1 },
		"withheld with title": func(b *Board) {
			b.Members[2].CurrentTasks[0].Title = "leak"
		},
		"withheld with id": func(b *Board) {
			b.Members[2].CurrentTasks[0].TaskID = "leak"
		},
		"sensitive and withheld": func(b *Board) {
			b.Members[2].CurrentTasks[0].Sensitive = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := board
			bad.Members = append([]Member(nil), board.Members...)
			for i := range bad.Members {
				bad.Members[i].CurrentTasks = append([]CurrentTask(nil), board.Members[i].CurrentTasks...)
			}
			mutate(&bad)
			if err := bad.Validate(); err == nil {
				t.Fatal("Validate succeeded, want error")
			}
		})
	}
	if TaskRowFits("task with spaces", "Title") {
		t.Fatal("space id fits board shape")
	}
	if !TaskRowFits("task-1", "Title") {
		t.Fatal("ordinary task does not fit board shape")
	}
}

// Render shows omitted rows, review seats, and markers plainly —
// a trimmed board never looks whole.
func TestBoardRenderShowsOmittedAndMarkers(t *testing.T) {
	started := boardTime.Add(-time.Hour)
	board := Board{
		GeneratedAt:    boardTime,
		OmittedMembers: 2,
		Members: []Member{
			{Name: "worker-a", Role: protocol.RoleWorker, Presence: PresencePresent,
				OmittedTasks: 3,
				CurrentTasks: []CurrentTask{
					{TaskID: "task-1", Title: "Fix pricing", State: "running", StartedAt: &started},
				}},
			{Name: "reviewer-a", Role: protocol.RoleReviewer, Presence: PresenceStale,
				CurrentTasks: []CurrentTask{
					{TaskID: "task-2", Title: "Check totals", State: "awaiting_review", StartedAt: &started, Reviewing: true},
					{State: "awaiting_review", StartedAt: &started, Sensitive: true, Reviewing: true},
					{State: "running", StartedAt: &started, Withheld: true},
				}},
			{Name: "worker-b", Role: protocol.RoleWorker, Presence: PresenceAbsent},
		},
	}
	out := Render(board)
	for _, want := range []string{
		"worker-a role=worker presence=present",
		`current task: task-1 "Fix pricing" state=running`,
		"+3 more current task(s) not shown (board size limit)",
		`reviewing task: task-2 "Check totals" state=awaiting_review`,
		"reviewing task: sensitive work (details stay with the member)",
		"current task: details withheld (task record does not fit the board shape)",
		"worker-b role=worker presence=absent\n  current task: none",
		"+2 more member(s) not shown (board size limit)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("render lacks %q:\n%s", want, out)
		}
	}
}
