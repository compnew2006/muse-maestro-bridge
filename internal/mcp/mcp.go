// Package bridgemcp is the MCP interface over the bridge (Task 12):
// the tools an awake member agent calls — send_task, ask_memory,
// submit_result, review_verdict, team_status — through Muse's
// custom-connector path or a local stdio client.
//
// MCP is an interface, never the wake mechanism. A tool call
// produces exactly the envelope the native path produces (same
// sealing, same lifecycle record, same owner gates, same
// idempotency) and then stops: delivery and waking the recipient
// remain the persistent client's job (Task 4, ADR-0003). Nothing
// here polls, claims, or wakes anyone, and no tool waits for a
// reply.
//
// Identity: the server acts only as its host identity — the
// maestro service or one member client, whichever opened it. Tool
// schemas carry no sender/actor field, so identity mismatch is
// structurally impossible, and direction rules are the bridge's
// own: send_task is maestro-only (task.assign), submit_result and
// review_verdict are member-only, and the maestro cannot fabricate
// a member's result or verdict. Owner approval is never a tool
// argument; sensitive work assigned through MCP parks at the same
// owner gate as native assignment.
//
// Module boundary: this package is its own Go module
// (internal/mcp/go.mod) so the official MCP SDK dependency lives
// here alone; the core module carries no MCP dependency (ADR-0004).
package bridgemcp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ErrForbidden marks a tool the host identity may not use: the
// bridge's direction rules, enforced before anything is queued.
var ErrForbidden = errors.New("bridgemcp: outside the agreed scope for this identity")

// SendTaskInput is one maestro assignment. Member empty puts the
// task in the available queue. Sensitivity and classification are
// the maestro's recorded judgment (ADR-0006); a listed sensitive
// action makes the task sensitive and parks it at the owner gate.
type SendTaskInput struct {
	TaskID               string   `json:"task_id,omitempty" jsonschema:"caller-chosen task id for retry safety; generated when empty"`
	Member               string   `json:"member,omitempty" jsonschema:"named assignee; empty puts the task in the available queue"`
	Candidates           []string `json:"candidates,omitempty" jsonschema:"available-queue candidates; empty means any eligible member"`
	Title                string   `json:"title" jsonschema:"short task title"`
	Goal                 string   `json:"goal" jsonschema:"what done looks like"`
	ScopeOfWork          string   `json:"scope_of_work" jsonschema:"bounds of the work"`
	Sensitivity          string   `json:"sensitivity" jsonschema:"normal, large, or sensitive"`
	ClassificationReason string   `json:"classification_reason" jsonschema:"why this sensitivity, recorded"`
	SensitiveActions     []string `json:"sensitive_actions" jsonschema:"approved-list actions the task involves; empty list is a claim none apply"`
	SideEffectClass      string   `json:"side_effect_class" jsonschema:"repeatable, idempotent-keyed, or never-auto-retry"`
	Deliverable          string   `json:"deliverable" jsonschema:"what the executor hands back"`
	Deadline             string   `json:"deadline,omitempty" jsonschema:"optional RFC3339 deadline"`
	// Agent Contract Protocol bounds (ADR-0008); omitted fields
	// take the maestro default, so the assignment always
	// carries a contract.
	ContextHandle     string   `json:"context_handle,omitempty" jsonschema:"contract context handle the result must echo; default ctx-<task-id>"`
	FileScope         []string `json:"file_scope,omitempty" jsonschema:"contract file scope entries"`
	Tools             []string `json:"tools,omitempty" jsonschema:"contract tools allowed"`
	TimeBudgetSeconds int      `json:"time_budget_seconds,omitempty" jsonschema:"contract time budget in seconds"`
	AllowedActions    []string `json:"allowed_actions,omitempty" jsonschema:"contract allowed actions"`
	RequiredEvidence  []string `json:"required_evidence,omitempty" jsonschema:"evidence kinds the result must carry: tests_passed, file_checksum, source_confirmed, qualified_review, execution_receipt"`
	AllowedEffects    []string `json:"allowed_effects,omitempty" jsonschema:"contract effect types the task may propose: external_send, external_publish, spend, delete_overwrite, settings_change, disclose, internal_write, read_only; default read_only+internal_write; declaring a sensitive effect parks the task at the owner gate"`
}

// SendTaskOutput is the recorded task after assignment.
type SendTaskOutput struct {
	TaskID        string `json:"task_id"`
	State         string `json:"state"`
	Assignee      string `json:"assignee,omitempty"`
	Mode          string `json:"mode"`
	Sensitivity   string `json:"sensitivity"`
	ContextHandle string `json:"context_handle,omitempty"`
	Note          string `json:"note"`
}

// AskMemoryInput is one RoMem-lite memory question to a member.
type AskMemoryInput struct {
	To             string `json:"to" jsonschema:"member whose memory is asked"`
	Question       string `json:"question" jsonschema:"the specific question"`
	WhyNeeded      string `json:"why_needed" jsonschema:"why the asker needs it"`
	TaskID         string `json:"task_id,omitempty" jsonschema:"task this question serves, if any"`
	Scope          string `json:"scope,omitempty" jsonschema:"private, pairwise (default), or subteam"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"retry-safe key; same key and content dedups"`
}

// VerificationInput is one verification-evidence item backing a
// result (ADR-0008). file_checksum requires sha256.
type VerificationInput struct {
	Kind   string `json:"kind" jsonschema:"tests_passed, file_checksum, source_confirmed, qualified_review, or execution_receipt"`
	Detail string `json:"detail" jsonschema:"what was checked and its result"`
	SHA256 string `json:"sha256,omitempty" jsonschema:"64 lowercase hex; required for file_checksum"`
	Ref    string `json:"ref,omitempty" jsonschema:"reference the evidence points at; for file_checksum, when files are named it must match one of them"`
}

// StructuredErrorInput is an honest coded failure instead of a
// completion claim; the gate returns it without completing.
type StructuredErrorInput struct {
	Code   string `json:"code" jsonschema:"member result-error code only (blocked, out_of_scope, tool_unavailable, time_budget_exceeded, permission_denied, execution_failed, source_unavailable); gate codes are not accepted"`
	Detail string `json:"detail,omitempty" jsonschema:"human detail accompanying the code"`
}

// SubmitResultInput is the executor's structured result.
type SubmitResultInput struct {
	TaskID          string                `json:"task_id" jsonschema:"task being delivered"`
	Outcome         string                `json:"outcome" jsonschema:"what was done"`
	Evidence        string                `json:"evidence" jsonschema:"evidence, not assertion"`
	Files           []string              `json:"files,omitempty" jsonschema:"artifact references, if any"`
	OpenRisks       []string              `json:"open_risks" jsonschema:"open risks; empty list is a claim there are none"`
	CitedInsights   []string              `json:"cited_insights,omitempty" jsonschema:"memory.answer envelope ids actually used"`
	PlanRevision    int                   `json:"plan_revision" jsonschema:"plan revision this result answers"`
	ContextHandle   string                `json:"context_handle,omitempty" jsonschema:"contract context handle echoed from task.assign"`
	Verification    []VerificationInput   `json:"verification,omitempty" jsonschema:"verification evidence of the contract's required kinds"`
	Error           *StructuredErrorInput `json:"error,omitempty" jsonschema:"honest structured error instead of a completion claim"`
	ExecutedEffects []int64               `json:"executed_effects,omitempty" jsonschema:"effect-log ids of every effect confirmed executed for this task; the gate returns the result contract_violation if the claim and the log disagree in either direction"`
	IdempotencyKey  string                `json:"idempotency_key,omitempty" jsonschema:"retry-safe key; same key and content dedups"`
}

// ReviewVerdictInput is one reviewer's independent verdict.
type ReviewVerdictInput struct {
	TaskID         string   `json:"task_id" jsonschema:"task under review"`
	Verdict        string   `json:"verdict" jsonschema:"accept, repair, or reject"`
	Reason         string   `json:"reason" jsonschema:"why, recorded"`
	Findings       []string `json:"findings" jsonschema:"actionable findings; repair and reject require at least one"`
	FindingCodes   []string `json:"finding_codes,omitempty" jsonschema:"finding codes only (finding_*), at most one per finding, repair/reject verdicts only"`
	ResultRef      string   `json:"result_ref" jsonschema:"result envelope id under review"`
	Round          int      `json:"round" jsonschema:"review round"`
	CitedInsights  []string `json:"cited_insights,omitempty" jsonschema:"memory.answer envelope ids actually used"`
	IdempotencyKey string   `json:"idempotency_key,omitempty" jsonschema:"retry-safe key; same key and content dedups"`
}

// ProposeEffectInput is one effect proposal to the maestro's
// deterministic monitor (ADR-0009). The decision returns later as
// effect.decision; deny means stop; needs_approval means wait for the owner's one-effect-once decision, then re-propose with the same key.
type ProposeEffectInput struct {
	TaskID         string `json:"task_id" jsonschema:"task the effect belongs to"`
	EffectType     string `json:"effect_type" jsonschema:"external_send, external_publish, spend, delete_overwrite, settings_change, disclose, internal_write, or read_only"`
	ContextHandle  string `json:"context_handle" jsonschema:"contract context handle echoed from task.assign"`
	Description    string `json:"description" jsonschema:"what the effect does"`
	Target         string `json:"target" jsonschema:"who or what the effect acts on"`
	EffectKey      string `json:"effect_key" jsonschema:"idempotency key for this effect; redelivery is the same effect, never a second one"`
	PlanRevision   int    `json:"plan_revision" jsonschema:"plan revision this proposal answers"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"envelope retry-safe key; same key and content dedups"`
}

// ConfirmEffectInput is the execution receipt for an allowed effect.
type ConfirmEffectInput struct {
	TaskID         string `json:"task_id" jsonschema:"task the effect belongs to"`
	EffectID       int64  `json:"effect_id" jsonschema:"effect id from the allow decision"`
	EffectKey      string `json:"effect_key" jsonschema:"the proposal's effect idempotency key"`
	Receipt        string `json:"receipt" jsonschema:"execution receipt: what happened, with its reference"`
	PlanRevision   int    `json:"plan_revision" jsonschema:"plan revision this confirmation answers"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"envelope retry-safe key; same key and content dedups"`
}

// TeamStatusInput takes no arguments: status is scoped by the host
// identity, never widened by the caller.
type TeamStatusInput struct{}

// EnvelopeOutput reports one queued/sent bridge envelope.
type EnvelopeOutput struct {
	EnvelopeID string `json:"envelope_id"`
	From       string `json:"from"`
	To         string `json:"to"`
	Type       string `json:"type"`
	TaskID     string `json:"task_id,omitempty"`
	Sent       bool   `json:"sent"`
	Duplicate  bool   `json:"duplicate"`
	Note       string `json:"note"`
}

// CurrentTaskStatus is one current-task line from the team board
// (ADR-0016): title, state, and start time for normal work; a
// sensitive task carries only the sensitive marker, its state,
// and its start — never its title or id, and never results or
// evidence. Withheld is the same marker for a task record that
// does not fit the board shape; Reviewing marks a review seat
// still owed a verdict.
type CurrentTaskStatus struct {
	TaskID    string `json:"task_id,omitempty"`
	Title     string `json:"title,omitempty"`
	State     string `json:"state"`
	StartedAt string `json:"started_at,omitempty"`
	Sensitive bool   `json:"sensitive,omitempty"`
	Withheld  bool   `json:"withheld,omitempty"`
	Reviewing bool   `json:"reviewing,omitempty"`
}

// MemberStatus is one roster/peer line: identity metadata only, no
// key material and no fingerprints. Presence and CurrentTasks
// come from the team board when one is available.
type MemberStatus struct {
	Name         string              `json:"name"`
	Role         string              `json:"role"`
	DefaultRole  string              `json:"default_role,omitempty"`
	Confirmed    bool                `json:"confirmed"`
	Revoked      bool                `json:"revoked"`
	SkillVersion string              `json:"skill_version,omitempty"`
	LastSeenAt   string              `json:"last_seen_at,omitempty"`
	Presence     string              `json:"presence,omitempty"`
	CurrentTasks []CurrentTaskStatus `json:"current_tasks,omitempty"`
	// OmittedTasks counts current tasks the board size limit
	// left off this row; the row is not the whole picture when
	// it is non-zero.
	OmittedTasks int `json:"omitted_tasks,omitempty"`
}

// TaskStatus is one task line from the maestro record.
// FalseCommits counts completion claims the verification gate
// returned; HonestErrors counts honest structured errors it
// returned — recorded, but not false commits.
type TaskStatus struct {
	TaskID        string `json:"task_id"`
	Title         string `json:"title"`
	State         string `json:"state"`
	Assignee      string `json:"assignee,omitempty"`
	Sensitivity   string `json:"sensitivity"`
	ContextHandle string `json:"context_handle,omitempty"`
	FalseCommits  int    `json:"false_commits,omitempty"`
	HonestErrors  int    `json:"honest_errors,omitempty"`
}

// TeamStatusOutput is scoped by host identity: the maestro sees
// the roster and task record; a member sees itself, its pinned
// peers, its own queue counts, and the team board (names, roles,
// presence, current tasks) from the newest board it received,
// with a fresh board requested for the next look (ADR-0016).
type TeamStatusOutput struct {
	Scope            string         `json:"scope"`
	Self             string         `json:"self"`
	Role             string         `json:"role"`
	Members          []MemberStatus `json:"members"`
	Tasks            []TaskStatus   `json:"tasks,omitempty"`
	TaskCounts       map[string]int `json:"task_counts,omitempty"`
	Queue            map[string]int `json:"queue,omitempty"`
	BoardGeneratedAt string         `json:"board_generated_at,omitempty"`
	BoardRequested   bool           `json:"board_requested,omitempty"`
	// OmittedMembers counts confirmed members the board size
	// limit left off; the roster shown is not whole when it is
	// non-zero.
	OmittedMembers int    `json:"omitted_members,omitempty"`
	Note           string `json:"note"`
}

// Bridge is the port the MCP tools call. Two adapters implement it
// over the native paths: MaestroBridge over the maestro service,
// MemberBridge over one member client. Neither adapter invents a
// second envelope shape or sits outside a gate.
type Bridge interface {
	SendTask(ctx context.Context, in SendTaskInput) (SendTaskOutput, error)
	AskMemory(ctx context.Context, in AskMemoryInput) (EnvelopeOutput, error)
	SubmitResult(ctx context.Context, in SubmitResultInput) (EnvelopeOutput, error)
	ReviewVerdict(ctx context.Context, in ReviewVerdictInput) (EnvelopeOutput, error)
	ProposeEffect(ctx context.Context, in ProposeEffectInput) (EnvelopeOutput, error)
	ConfirmEffect(ctx context.Context, in ConfirmEffectInput) (EnvelopeOutput, error)
	TeamStatus(ctx context.Context, in TeamStatusInput) (TeamStatusOutput, error)
}

const noWake = "MCP does not wake anyone: the envelope travels the bridge and the recipient's persistent client delivers and wakes."

// NewServer builds the MCP server exposing the bridge
// tools over the given host identity.
func NewServer(bridge Bridge) *sdk.Server {
	server := sdk.NewServer(&sdk.Implementation{
		Name: "wakilmesh", Version: "1.22.0",
	}, &sdk.ServerOptions{
		Instructions: "Bridge tools for an awake agent. " + noWake +
			" You act only as the host identity; sensitive work still waits for owner approval.",
	})
	sdk.AddTool(server, &sdk.Tool{
		Name: "send_task",
		Description: "Assign a task as the maestro (named member, or available queue when member is empty). " +
			"Maestro-only. Sensitive work parks at the owner gate. " + noWake,
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in SendTaskInput) (*sdk.CallToolResult, SendTaskOutput, error) {
		out, err := bridge.SendTask(ctx, in)
		return nil, out, err
	})
	sdk.AddTool(server, &sdk.Tool{
		Name: "ask_memory",
		Description: "Ask a member a RoMem-lite memory question (scoped insight back, never raw records). " +
			"The answer returns through the bridge later; this call does not wait. " + noWake,
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in AskMemoryInput) (*sdk.CallToolResult, EnvelopeOutput, error) {
		out, err := bridge.AskMemory(ctx, in)
		return nil, out, err
	})
	sdk.AddTool(server, &sdk.Tool{
		Name:        "submit_result",
		Description: "Submit your structured result for a task to the maestro. Member-only. " + noWake,
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in SubmitResultInput) (*sdk.CallToolResult, EnvelopeOutput, error) {
		out, err := bridge.SubmitResult(ctx, in)
		return nil, out, err
	})
	sdk.AddTool(server, &sdk.Tool{
		Name: "review_verdict",
		Description: "Record your independent review verdict (accept, repair, or reject) with the maestro. " +
			"Member-only; verdicts never go reviewer-to-reviewer. " + noWake,
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in ReviewVerdictInput) (*sdk.CallToolResult, EnvelopeOutput, error) {
		out, err := bridge.ReviewVerdict(ctx, in)
		return nil, out, err
	})
	sdk.AddTool(server, &sdk.Tool{
		Name: "propose_effect",
		Description: "Propose an effect to the maestro's deterministic monitor before executing it (ADR-0009). " +
			"Member-only. The decision returns as effect.decision; deny means stop; needs_approval means wait for the owner's one-effect-once decision, then re-propose with the same key. " + noWake,
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in ProposeEffectInput) (*sdk.CallToolResult, EnvelopeOutput, error) {
		out, err := bridge.ProposeEffect(ctx, in)
		return nil, out, err
	})
	sdk.AddTool(server, &sdk.Tool{
		Name:        "confirm_effect",
		Description: "Confirm execution of an allowed effect with its receipt. Member-only. " + noWake,
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in ConfirmEffectInput) (*sdk.CallToolResult, EnvelopeOutput, error) {
		out, err := bridge.ConfirmEffect(ctx, in)
		return nil, out, err
	})
	sdk.AddTool(server, &sdk.Tool{
		Name:        "team_status",
		Description: "Team status scoped by your host identity: roster and tasks at the maestro; at a member, self/peers/queue plus the team board (names, roles, presence, current tasks; sensitive tasks show no title or id), requesting a fresh board for the next look unless the newest is seconds old (coalesced; the note says which).",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in TeamStatusInput) (*sdk.CallToolResult, TeamStatusOutput, error) {
		out, err := bridge.TeamStatus(ctx, in)
		return nil, out, err
	})
	return server
}

// MinTokenBytes is the shortest bearer token the HTTP transport
// accepts: the token is the only thing between a network caller
// and the host identity, so a short one will not start.
const MinTokenBytes = 32

// HTTPHandler serves the MCP server over streamable HTTP behind a
// bearer token (the Muse custom-connector API-key path). The token
// comes from the operator's environment or a 0600 file, never from
// the repo, and is compared in constant time. Stdio needs no
// token: the process boundary and the identity file are the gate.
func HTTPHandler(bridge Bridge, token string) (http.Handler, error) {
	if len(token) < MinTokenBytes {
		return nil, fmt.Errorf("bridgemcp: HTTP token must be at least %d bytes; choosing not to serve the host identity behind a short token", MinTokenBytes)
	}
	server := NewServer(bridge)
	inner := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server {
		return server
	}, &sdk.StreamableHTTPOptions{JSONResponse: true})
	want := "Bearer " + token
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		inner.ServeHTTP(w, r)
	}), nil
}

// scopeOrDefault validates a caller scope string.
func scopeOrDefault(raw string) (string, error) {
	if raw == "" {
		return "pairwise", nil
	}
	switch raw {
	case "private", "pairwise", "subteam":
		return raw, nil
	}
	return "", fmt.Errorf("bridgemcp: unknown scope %q (private, pairwise, subteam)", raw)
}

func envelopeNote(sent, duplicate bool) string {
	parts := []string{noWake}
	if duplicate {
		parts = append(parts, "Duplicate retry: the original envelope stands, no second copy queued.")
	} else if sent {
		parts = append(parts, "Relay accepted the envelope.")
	} else {
		parts = append(parts, "Envelope is durably on the bridge; the daemon/relay path delivers it.")
	}
	return strings.Join(parts, " ")
}
