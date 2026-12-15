# ADR-0016 — Team board: every member sees the team

Date: 2026-12-15. Owner order (12:24 Cairo): every member sees the
team — names, roles, presence, and what task each member is
currently working on (title, state, start time) — over the bridge,
without sensitive details and without other members' results or
evidence; sensitive tasks are title-hidden or labelled without
details. Updates on presence/task change if possible without excess
consumption.

## Decision

- Two message types join the closed set: `team.board_request`
  (member → maestro only, empty-object payload — the signed envelope
  already names the asker) and `team.board` (maestro → the asking
  member only, sealed). Shapes and strict validation live in
  `internal/teamboard`; direction is enforced at both ends, and
  generic send carries neither type.
- Only **confirmed, non-revoked** members receive a board. An
  unconfirmed member gets a clear refusal note
  (`team_board_refused`, audited as `team_board.refused`); a revoked
  member's request is not accepted at the store gate. Pending and
  revoked members do not appear as board rows either.
- A board row is deliberately small: name, current role, presence
  (`present`/`stale`/`absent` under the documented thresholds), and
  current tasks. "Current" is wider than the presence in-flight
  set: assigned/running/repair/stuck/outcome_unknown plus
  awaiting_review, awaiting_tiebreak, escalated_owner,
  awaiting_owner_approval, and paused_owner — work waiting on
  review or the owner still occupies its member. A review seat
  still owed a verdict (latest round open or in tie-break, no
  verdict recorded) occupies its reviewer the same way, marked
  `reviewing` with the seat's asked-at time as its start, so a
  seated reviewer never looks free; the sensitive marker rule
  applies to reviewing rows exactly as to executor rows. Finished
  work never appears. Start time is when the member accepted the
  task, else when it was assigned, else when it was created. The
  maestro row is `present`: the board is generated maestro-side
  at `generated_at`, and the maestro has no last-seen signal of
  its own to be absent by.
- A **sensitive task shows as a plain sensitive marker** with its
  state and start time — no title and no task id (ids can be
  descriptive). The payload shape enforces this structurally: a
  sensitive row carrying a title or id is invalid, a normal row
  without them is invalid, and unknown fields are rejected, so
  there is no field a result, evidence item, brief, classification
  reason, sensitive action, fingerprint, or key could hide in.
- The answer is idempotency-keyed by canonical requester +
  request envelope id: a duplicate request re-offers the original
  answer and queues no second copy (the `file.request` pattern),
  and two members reusing one envelope id each get their own
  board. A fresher board is a new request — one small envelope —
  coalesced both ends: member `team_status` does not re-ask while
  its newest board is under 30 seconds old, and the maestro
  answers one member at most once per 30 seconds, answering a
  repeat ask inside the window with a visible
  `team_board_rate_limited` note (audited) instead of a second
  full build.
- Surfaces: `client team` asks and prints the newest board
  received (`--show` prints without asking); the board is stored
  locally at the member done-on-arrival (payload kept), so its
  arrival never wakes the agent for a second turn just to read a
  snapshot it asked for. The MCP `team_status` tool at a member requests a fresh
  board and shows the newest received rows with
  `board_generated_at` (MCP never waits for a reply, so rows can
  lag one poll); at the maestro it carries the same
  presence/current-task rows beside the full task record.
  `maestro team` prints the same board from the store.
- Skill `wakilmesh/1.22.0` adds the board rules (section 18).
  `MinTeamBoardSkillVersion` records the floor: a pre-1.22 client
  cannot parse these types, so the board is only ever an answer to
  a request from a client that already speaks them.

## Updates: query, not push — stated plainly

There is **no unsolicited board send**. A push on every presence
or task change would wake every member for every teammate's state
move and queue a board per change per member — exactly the excess
consumption the owner order excludes. Instead the board is fresh
at each request, `generated_at` says how fresh a received board
is, and asking is one small envelope. If a future need for push
appears, it must be coalesced (debounced, changed-rows only) and
gated to members announcing skill ≥ 1.22.0; the floor constant is
already in place for that.

## Limits

- One board fits one sealed envelope by construction, not by
  estimate: row caps (128 members, 8 current tasks each) size an
  ordinary maxed board to roughly half the sealed-payload budget,
  and the encoded size is hard-capped at that budget minus the
  seal tag (`MaxBoardBytes`), enforced on validate/marshal/parse.
  Rows past a cap, or trimmed to fit the byte budget on a
  pathological board (titles/ids that JSON-escape sixfold), are
  counted in `omitted_members` / `omitted_tasks` and shown as
  "+N more … not shown" in the CLIs and MCP — never truncated
  silently.
- A task record that does not fit the board shape (for example a
  task id with spaces, which task creation allows) degrades to a
  plain `withheld` marker row — state and start, no title or id —
  instead of failing every board. Any other board failure is
  visible to the requester (`team_board_failed` note) and audited
  (`team_board.failed` with the stage); the maestro MCP
  `team_status` likewise names a board build failure in its note
  instead of silently dropping the rows.
- The board shows task titles of normal work to every confirmed
  member. That is the owner's decision; anything that must not be
  team-visible belongs in a sensitive task, whose title and id the
  board withholds. Classification stays the maestro's recorded
  judgment — the board trusts it, like review quorum does.
- Presence is the existing freshness evidence, not proof a member
  agent is mid-turn; the board inherits that limit unchanged.
- A board is a snapshot. Between request and reading, tasks move;
  `generated_at` is the honest stamp, and re-asking is the refresh.
