package bridgemcp_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"wakilmesh/internal/client"
	"wakilmesh/internal/maestro"
	bridgemcp "wakilmesh/internal/mcp"
	"wakilmesh/internal/memory"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

var t0 = time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)

// fakeRelay mirrors the Worker mailbox shape just enough for a
// member client to join and send: one-time invite in, bearer token
// out, sends stored. It decides nothing, like the real relay.
type fakeRelay struct {
	mu       sync.Mutex
	messages []relayMessage
}

type relayMessage struct {
	ID, Sender, To, Body string
}

func (f *fakeRelay) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/join", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Member, Invite string }
		json.NewDecoder(r.Body).Decode(&body)
		if body.Invite != "invite-"+body.Member {
			w.WriteHeader(401)
			json.NewEncoder(w).Encode(map[string]string{"error": "invite_invalid_used_or_expired"})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"member": body.Member, "token": "token-" + body.Member})
	})
	mux.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		sender := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer token-")
		if sender == "" || sender == r.Header.Get("Authorization") {
			w.WriteHeader(401)
			return
		}
		var body struct{ ID, To, Body string }
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, m := range f.messages {
			if m.ID == body.ID {
				if m.Sender == sender && m.To == body.To && m.Body == body.Body {
					json.NewEncoder(w).Encode(map[string]any{"id": body.ID, "queued": true, "duplicate": true})
					return
				}
				w.WriteHeader(409)
				return
			}
		}
		f.messages = append(f.messages, relayMessage{body.ID, sender, body.To, body.Body})
		json.NewEncoder(w).Encode(map[string]any{"id": body.ID, "queued": true})
	})
	mux.HandleFunc("/inbox", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"member": "x", "messages": []any{}})
	})
	mux.HandleFunc("/ack", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"acked": true})
	})
	return mux
}

func mustIdentity(t *testing.T, name string, role protocol.Role) *protocol.Identity {
	t.Helper()
	id, err := protocol.GenerateIdentity(name, role)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// maestroFixture is a real maestro service (nil mailbox: mail queues
// durably in the store) with a confirmed worker and reviewer.
type maestroFixture struct {
	svc      *maestro.Service
	st       *store.Store
	maestro  *protocol.Identity
	worker   *protocol.Identity
	reviewer *protocol.Identity
}

func newMaestroFixture(t *testing.T) *maestroFixture {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "maestro.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &maestroFixture{
		st:       st,
		maestro:  mustIdentity(t, "maestro", protocol.RoleMaestro),
		worker:   mustIdentity(t, "worker-a", protocol.RoleWorker),
		reviewer: mustIdentity(t, "reviewer-a", protocol.RoleReviewer),
	}
	for _, id := range []*protocol.Identity{f.maestro, f.worker, f.reviewer} {
		if _, err := st.RegisterMember(id.Public(), "muse-bridge/1.10.0", nil, "owner", t0); err != nil {
			t.Fatal(err)
		}
		if err := st.ConfirmFingerprint(id.Member(), id.Fingerprint(), "owner", t0); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := maestro.NewService(st, f.maestro, nil,
		maestro.Config{Now: func() time.Time { return t0 },
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc
	return f
}

// memberFixture is a joined member client against the fake relay.
func newMemberClient(t *testing.T, name string, role protocol.Role) (*client.Client, *protocol.Identity) {
	t.Helper()
	relay := &fakeRelay{}
	server := httptest.NewServer(relay.handler())
	t.Cleanup(server.Close)
	maestroID := mustIdentity(t, "maestro", protocol.RoleMaestro)
	dir := t.TempDir()
	c, err := client.Init(client.InitOptions{
		DBPath:             filepath.Join(dir, "client.db"),
		IdentityPath:       filepath.Join(dir, "identity.json"),
		TokenPath:          filepath.Join(dir, "mailbox.token"),
		Member:             name,
		Role:               role,
		SkillVersion:       "muse-bridge/1.10.0",
		MailboxURL:         server.URL,
		Maestro:            maestroID.Public(),
		MaestroFingerprint: maestroID.Fingerprint(),
		Now:                func() time.Time { return t0 },
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ctx := context.Background()
	if err := c.JoinMailbox(ctx, "invite-"+name); err != nil {
		t.Fatal(err)
	}
	if err := c.Join(ctx, "protocol-invite-secret"); err != nil {
		t.Fatal(err)
	}
	return c, maestroID
}

// connect wires an MCP client to the bridge server in memory: the
// list-tools / call-tool path an awake agent uses.
func connect(t *testing.T, bridge bridgemcp.Bridge) *sdk.ClientSession {
	t.Helper()
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	server := bridgemcp.NewServer(bridge)
	if _, err := server.Connect(context.Background(), serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := sdk.NewClient(&sdk.Implementation{Name: "test-agent", Version: "v0"}, nil)
	session, err := mcpClient.Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func callTool(t *testing.T, session *sdk.ClientSession, name string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	res, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

func structured(t *testing.T, res *sdk.CallToolResult) map[string]any {
	t.Helper()
	if res.IsError {
		text := ""
		for _, c := range res.Content {
			if tc, ok := c.(*sdk.TextContent); ok {
				text += tc.Text
			}
		}
		t.Fatalf("tool error: %s", text)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("structured content %s: %v", raw, err)
	}
	return out
}

func TestToolSchemasListExactlySevenTools(t *testing.T) {
	f := newMaestroFixture(t)
	session := connect(t, bridgemcp.NewMaestroBridge(f.svc))
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"send_task":      {"title", "goal", "scope_of_work", "sensitivity", "classification_reason", "sensitive_actions", "side_effect_class", "deliverable"},
		"ask_memory":     {"to", "question", "why_needed"},
		"submit_result":  {"task_id", "outcome", "evidence", "open_risks", "plan_revision"},
		"review_verdict": {"task_id", "verdict", "reason", "findings", "result_ref", "round"},
		"propose_effect": {"task_id", "effect_type", "context_handle", "description", "target", "effect_key", "plan_revision"},
		"confirm_effect": {"task_id", "effect_id", "effect_key", "receipt", "plan_revision"},
		"team_status":    {},
	}
	if len(list.Tools) != len(want) {
		t.Fatalf("tools = %d, want %d: %+v", len(list.Tools), len(want), list.Tools)
	}
	for _, tool := range list.Tools {
		required, ok := want[tool.Name]
		if !ok {
			t.Fatalf("unexpected tool %q", tool.Name)
		}
		schema, _ := json.Marshal(tool.InputSchema)
		var parsed struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(schema, &parsed); err != nil {
			t.Fatalf("%s schema %s: %v", tool.Name, schema, err)
		}
		for _, field := range required {
			found := false
			for _, r := range parsed.Required {
				if r == field {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: %q not required in schema %s", tool.Name, field, schema)
			}
		}
		// No identity mismatch and no forged owner approval: the caller
		// identity is the host identity, never a tool argument.
		for _, banned := range []string{"from", "owner_approval", "actor", "token", "secret"} {
			if _, present := parsed.Properties[banned]; present {
				t.Errorf("%s: schema exposes banned field %q", tool.Name, banned)
			}
		}
		if !strings.Contains(tool.Description, "does not wake") &&
			tool.Name != "team_status" {
			t.Errorf("%s: description must state MCP does not wake anyone: %q", tool.Name, tool.Description)
		}
	}
}

func sendTaskArgs() map[string]any {
	return map[string]any{
		"task_id": "task-mcp-1", "member": "worker-a",
		"title": "t", "goal": "summarize the report", "scope_of_work": "s",
		"sensitivity": "normal", "classification_reason": "routine",
		"sensitive_actions": []string{}, "side_effect_class": "repeatable",
		"deliverable": "d",
	}
}

func TestMaestroSendTaskAndAskMemoryProduceNativeEnvelopes(t *testing.T) {
	f := newMaestroFixture(t)
	session := connect(t, bridgemcp.NewMaestroBridge(f.svc))

	out := structured(t, callTool(t, session, "send_task", sendTaskArgs()))
	if out["task_id"] != "task-mcp-1" || out["state"] != "assigned" || out["assignee"] != "worker-a" {
		t.Fatalf("send_task output: %+v", out)
	}
	pending, err := f.st.PendingFor("worker-a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Envelope.Type != protocol.MessageTaskAssign ||
		pending[0].Envelope.From != "maestro" || pending[0].Envelope.TaskID != "task-mcp-1" {
		t.Fatalf("queued assign envelope: %+v", pending)
	}
	plain, err := pending[0].Envelope.OpenPayload(f.worker)
	if err != nil {
		t.Fatal(err)
	}
	assign, err := task.ParseAssign(plain)
	if err != nil {
		t.Fatal(err)
	}
	if assign.Goal != "summarize the report" || assign.OwnerApproval != task.OwnerApprovalNotRequired ||
		assign.PlanRevision != 1 || assign.AssignmentMode != task.ModeNamed {
		t.Fatalf("assign payload: %+v", assign)
	}

	// Sensitive work parks at the owner gate: recorded, no envelope.
	args := sendTaskArgs()
	args["task_id"] = "task-mcp-sensitive"
	args["sensitivity"] = "sensitive"
	args["sensitive_actions"] = []string{"external_send_publish"}
	out = structured(t, callTool(t, session, "send_task", args))
	if out["state"] != string(store.TaskAwaitingOwnerApproval) {
		t.Fatalf("sensitive send_task state: %+v", out)
	}
	pending, _ = f.st.PendingFor("worker-a", 10)
	if len(pending) != 1 {
		t.Fatalf("sensitive task queued an envelope before owner approval: %d pending", len(pending))
	}

	// ask_memory: same sealed memory.ask envelope as the native path.
	out = structured(t, callTool(t, session, "ask_memory", map[string]any{
		"to": "worker-a", "question": "what did we decide?", "why_needed": "task-mcp-1",
		"task_id": "task-mcp-1", "idempotency_key": "ask-1",
	}))
	if out["type"] != "memory.ask" || out["from"] != "maestro" || out["to"] != "worker-a" {
		t.Fatalf("ask_memory output: %+v", out)
	}
	pending, _ = f.st.PendingFor("worker-a", 10)
	var askEnv *protocol.Envelope
	for i := range pending {
		if pending[i].Envelope.Type == protocol.MessageMemoryAsk {
			askEnv = &pending[i].Envelope
		}
	}
	if askEnv == nil {
		t.Fatalf("no memory.ask queued: %+v", pending)
	}
	plain, err = askEnv.OpenPayload(f.worker)
	if err != nil {
		t.Fatal(err)
	}
	ask, err := memory.ParseAsk(plain)
	if err != nil {
		t.Fatal(err)
	}
	if ask.Question != "what did we decide?" || ask.TaskID != "task-mcp-1" {
		t.Fatalf("ask payload: %+v", ask)
	}
	// Retry with the same idempotency key is the same envelope.
	out = structured(t, callTool(t, session, "ask_memory", map[string]any{
		"to": "worker-a", "question": "what did we decide?", "why_needed": "task-mcp-1",
		"task_id": "task-mcp-1", "idempotency_key": "ask-1",
	}))
	if out["duplicate"] != true || out["envelope_id"] != askEnv.ID {
		t.Fatalf("ask_memory retry not idempotent: %+v vs %s", out, askEnv.ID)
	}

	// team_status: roster + tasks, no key material.
	out = structured(t, callTool(t, session, "team_status", map[string]any{}))
	raw, _ := json.Marshal(out)
	if out["scope"] != "maestro" || !strings.Contains(string(raw), "worker-a") ||
		!strings.Contains(string(raw), "task-mcp-1") {
		t.Fatalf("team_status: %s", raw)
	}
	for _, banned := range []string{"signing", "encryption", "fingerprint", "private"} {
		if strings.Contains(strings.ToLower(string(raw)), banned) {
			t.Fatalf("team_status leaks %q: %s", banned, raw)
		}
	}

	// The maestro cannot fabricate a member result or verdict.
	for _, name := range []string{"submit_result", "review_verdict"} {
		args := map[string]any{"task_id": "task-mcp-1", "outcome": "x", "evidence": "e",
			"open_risks": []string{}, "plan_revision": 1,
			"verdict": "accept", "reason": "r", "findings": []string{},
			"result_ref": "r1", "round": 1}
		res := callTool(t, session, name, args)
		if !res.IsError {
			t.Fatalf("maestro %s must be not accepted, got %+v", name, res.StructuredContent)
		}
	}
}

func TestMemberToolsProduceNativeEnvelopes(t *testing.T) {
	worker, maestroID := newMemberClient(t, "worker-a", protocol.RoleWorker)
	session := connect(t, bridgemcp.NewMemberBridge(worker))

	out := structured(t, callTool(t, session, "submit_result", map[string]any{
		"task_id": "task-1", "outcome": "summary done", "evidence": "e",
		"open_risks": []string{}, "plan_revision": 1, "idempotency_key": "result-1",
		"executed_effects": []int64{3, 7},
	}))
	if out["type"] != "task.result" || out["from"] != "worker-a" || out["to"] != "maestro" {
		t.Fatalf("submit_result output: %+v", out)
	}
	// Same envelope as the native path: a native client.Send with
	// the same key and payload (executed_effects included, ADR-0009
	// phase 4) dedups onto the MCP envelope.
	payload, _ := json.Marshal(task.Result{
		Outcome: "summary done", Evidence: "e", OpenRisks: []string{}, PlanRevision: 1,
		ExecutedEffects: []int64{3, 7},
	})
	native, err := worker.Send(context.Background(), client.SendParams{
		To: "maestro", Type: protocol.MessageTaskResult, TaskID: "task-1",
		Scope: protocol.ScopePairwise, Payload: payload, IdempotencyKey: "result-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !native.Duplicate || native.Envelope.ID != out["envelope_id"] {
		t.Fatalf("native send did not dedup onto MCP envelope: %+v vs %v", native, out["envelope_id"])
	}
	plain, err := native.Envelope.OpenPayload(maestroID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := task.ParseResult(plain); err != nil {
		t.Fatal(err)
	}

	// ask_memory to a pinned peer works; to an unknown peer does not accept.
	out = structured(t, callTool(t, session, "ask_memory", map[string]any{
		"to": "maestro", "question": "q?", "why_needed": "w", "idempotency_key": "ask-m1",
	}))
	if out["type"] != "memory.ask" {
		t.Fatalf("member ask_memory: %+v", out)
	}
	res := callTool(t, session, "ask_memory", map[string]any{
		"to": "stranger", "question": "q?", "why_needed": "w",
	})
	if !res.IsError {
		t.Fatal("ask_memory to unknown peer must be refused")
	}

	// A member cannot assign work: task.assign is maestro-only.
	res = callTool(t, session, "send_task", sendTaskArgs())
	if !res.IsError {
		t.Fatal("member send_task must be refused")
	}
	outbound, err := worker.Outbound(50)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range outbound {
		if item.Type == protocol.MessageTaskAssign {
			t.Fatalf("member queued a task.assign envelope: %+v", item)
		}
	}

	// team_status from a member is its own scope, not the roster.
	out = structured(t, callTool(t, session, "team_status", map[string]any{}))
	if out["scope"] != "member" || out["self"] != "worker-a" {
		t.Fatalf("member team_status: %+v", out)
	}
}

func TestReviewerVerdictProducesNativeEnvelope(t *testing.T) {
	reviewer, maestroID := newMemberClient(t, "reviewer-a", protocol.RoleReviewer)
	session := connect(t, bridgemcp.NewMemberBridge(reviewer))

	out := structured(t, callTool(t, session, "review_verdict", map[string]any{
		"task_id": "task-1", "verdict": "repair", "reason": "missing evidence",
		"findings": []string{"cite the source"}, "result_ref": "result-1",
		"round": 1, "idempotency_key": "verdict-1",
	}))
	if out["type"] != "review.verdict" || out["to"] != "maestro" {
		t.Fatalf("review_verdict output: %+v", out)
	}
	payload, _ := json.Marshal(task.ReviewVerdict{
		Verdict: task.VerdictRepair, Reason: "missing evidence",
		Findings: []string{"cite the source"}, ResultRef: "result-1", Round: 1,
	})
	native, err := reviewer.Send(context.Background(), client.SendParams{
		To: "maestro", Type: protocol.MessageReviewVerdict, TaskID: "task-1",
		Scope: protocol.ScopePairwise, Payload: payload, IdempotencyKey: "verdict-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !native.Duplicate || native.Envelope.ID != out["envelope_id"] {
		t.Fatalf("native verdict did not dedup onto MCP envelope: %+v vs %v", native, out["envelope_id"])
	}
	plain, err := native.Envelope.OpenPayload(maestroID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := task.ParseReviewVerdict(plain); err != nil {
		t.Fatal(err)
	}

	// Repair without findings is not accepted before anything queues.
	res := callTool(t, session, "review_verdict", map[string]any{
		"task_id": "task-1", "verdict": "repair", "reason": "r",
		"findings": []string{}, "result_ref": "result-1", "round": 1,
	})
	if !res.IsError {
		t.Fatal("repair verdict without findings must be refused")
	}
}

func TestInvalidInputsRefused(t *testing.T) {
	f := newMaestroFixture(t)
	session := connect(t, bridgemcp.NewMaestroBridge(f.svc))

	args := sendTaskArgs()
	args["sensitivity"] = "whatever"
	if res := callTool(t, session, "send_task", args); !res.IsError {
		t.Fatal("unknown sensitivity must be refused")
	}
	if res := callTool(t, session, "ask_memory", map[string]any{
		"to": "worker-a", "question": "", "why_needed": "w",
	}); !res.IsError {
		t.Fatal("empty memory question must be refused")
	}
	if res := callTool(t, session, "ask_memory", map[string]any{
		"to": "worker-a", "question": "q?", "why_needed": "w", "scope": "everyone",
	}); !res.IsError {
		t.Fatal("unknown scope must be refused")
	}
	if res := callTool(t, session, "ask_memory", map[string]any{
		"to": "stranger", "question": "q?", "why_needed": "w",
	}); !res.IsError {
		t.Fatal("ask_memory to unknown member must be refused")
	}
	pending, _ := f.st.PendingFor("worker-a", 10)
	if len(pending) != 0 {
		t.Fatalf("refused calls queued envelopes: %+v", pending)
	}
}

func TestHTTPAuthRejection(t *testing.T) {
	f := newMaestroFixture(t)
	bridge := bridgemcp.NewMaestroBridge(f.svc)

	if _, err := bridgemcp.HTTPHandler(bridge, "short"); err == nil {
		t.Fatal("short MCP token must be refused at startup")
	}
	if _, err := bridgemcp.HTTPHandler(bridge, ""); err == nil {
		t.Fatal("empty MCP token must be refused at startup")
	}
	token := strings.Repeat("t", 40)
	handler, err := bridgemcp.HTTPHandler(bridge, token)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	post := func(auth string) int {
		req, err := http.NewRequest("POST", server.URL,
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if code := post(""); code != http.StatusUnauthorized {
		t.Fatalf("no token: status %d, want 401", code)
	}
	if code := post("Bearer wrong-" + token); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status %d, want 401", code)
	}
	if code := post(token); code != http.StatusUnauthorized {
		t.Fatalf("token without Bearer scheme: status %d, want 401", code)
	}
	if code := post("Bearer " + token); code != http.StatusOK {
		t.Fatalf("correct token: status %d, want 200", code)
	}
}

// ADR-0009: an explicit empty allowed_effects list is not accepted,
// not silently widened to the default.
func TestSendTaskExplicitEmptyAllowedEffectsRefused(t *testing.T) {
	f := newMaestroFixture(t)
	bridge := bridgemcp.NewMaestroBridge(f.svc)
	_, err := bridge.SendTask(context.Background(), bridgemcp.SendTaskInput{
		TaskID: "task-empty-effects", Member: "worker-a",
		Title: "t", Goal: "g", ScopeOfWork: "s",
		Sensitivity: "normal", ClassificationReason: "routine",
		SensitiveActions: []string{}, SideEffectClass: "repeatable",
		Deliverable: "d", AllowedEffects: []string{},
	})
	if err == nil {
		t.Fatal("explicit empty allowed_effects accepted via MCP")
	}
}

// Repair (ADR-0011): the MCP bridge holds the member client in
// memory; when another process renames the member, team_status
// and sends adopt the new name without a bridge restart.
func TestMemberBridgeAdoptsRenameWithoutRestart(t *testing.T) {
	relay := &fakeRelay{}
	server := httptest.NewServer(relay.handler())
	t.Cleanup(server.Close)
	maestroID := mustIdentity(t, "maestro", protocol.RoleMaestro)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "client.db")
	identityPath := filepath.Join(dir, "identity.json")
	bridgeClient, err := client.Init(client.InitOptions{
		DBPath: dbPath, IdentityPath: identityPath,
		TokenPath: filepath.Join(dir, "mailbox.token"),
		Member:    "worker-a", Role: protocol.RoleWorker,
		SkillVersion: "wakilmesh/1.14.0", MailboxURL: server.URL,
		Maestro: maestroID.Public(), MaestroFingerprint: maestroID.Fingerprint(),
		Now:    func() time.Time { return t0 },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bridgeClient.Close() })
	ctx := context.Background()
	if err := bridgeClient.JoinMailbox(ctx, "invite-worker-a"); err != nil {
		t.Fatal(err)
	}
	if err := bridgeClient.Join(ctx, "protocol-invite-secret"); err != nil {
		t.Fatal(err)
	}
	session := connect(t, bridgemcp.NewMemberBridge(bridgeClient))
	out := structured(t, callTool(t, session, "team_status", map[string]any{}))
	if out["self"] != "worker-a" {
		t.Fatalf("team_status before rename: %+v", out)
	}

	// Another process on the same database renames the member.
	other, err := client.Open(dbPath, identityPath, client.Options{
		Now:    func() time.Time { return t0 },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, _, err := other.Rename("worker-a", "worker-b"); err != nil {
		t.Fatal(err)
	}

	out = structured(t, callTool(t, session, "team_status", map[string]any{}))
	if out["self"] != "worker-b" {
		t.Fatalf("team_status after rename: %+v, want self=worker-b", out)
	}
	out = structured(t, callTool(t, session, "submit_result", map[string]any{
		"task_id": "task-1", "outcome": "done", "evidence": "e",
		"open_risks": []string{}, "plan_revision": 1, "idempotency_key": "result-renamed",
	}))
	if out["from"] != "worker-b" {
		t.Fatalf("submit_result after rename: %+v, want from=worker-b", out)
	}
}
