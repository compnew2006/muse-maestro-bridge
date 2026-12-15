# MCP connector over the bridge (Task 12)

An optional MCP interface over the bridge for an **awake** agent: it
interacts with the bridge through tools instead of the CLI. **MCP wakes
nobody** — it is a request from an awake agent to a tool; notification and
wake are the persistent client's and the 5-second hook's responsibility
(ADR-0003). Every tool produces exactly the original path's envelope
(sealing, lifecycle registry, owner gates, idempotency) and then stops; no
waiting for a reply and no queue claiming.

## Tools

| Tool | Who | What |
| --- | --- | --- |
| `send_task` | maestro only | Assign a task to a named member or the available queue, under an Agent Contract Protocol contract (ADR-0008; omitted fields take the maestro default); sensitive work stops at the owner gate and no envelope is sent before approval |
| `ask_memory` | maestro or member | A RoMem-lite memory question to a member (at a member: to a pinned peer only); the reply returns over the bridge later |
| `submit_result` | member only | A structured result to the maestro: echoes the contract `context_handle` with `verification` evidence, or an honest structured `error`; the maestro gate returns an unverified result with a code |
| `review_verdict` | member only | An independent review verdict to the maestro (never reviewer-to-reviewer), with optional structured `finding_codes` |
| `team_status` | everyone, host-scoped | At the maestro: roster and tasks (with context handle and false-commit and honest-error counts per task); at a member: self, pinned peers, queue, and the team board (names, roles, presence, current tasks incl. `reviewing` seats and omitted-row counts; sensitive tasks show no title or id), requesting a fresh board for the next look unless the newest is seconds old (coalesced; the note says which) |

Identity is the host's identity only: there is no sender field in any
schema, so impersonation is structurally impossible, the maestro cannot
fabricate a member's result or verdict, and a member cannot assign work.
Owner approval is never a tool argument.

## Build and run

A separate Go module (`internal/mcp/go.mod`) so the official SDK dependency
(`github.com/modelcontextprotocol/go-sdk`) stays confined here and never
enters the bridge core (ADR-0004):

```sh
cd internal/mcp
~/go/bin/go build -o bridge-mcp ./cmd/bridge-mcp
~/go/bin/go test ./...
```

At the maestro (local stdio):

```sh
MAESTRO_DB=~/.muse-bridge/maestro.db \
MAESTRO_IDENTITY=~/.muse-bridge/maestro-identity.json \
MAESTRO_MAILBOX_URL=<relay> MAESTRO_MAILBOX_TOKEN=<from environment> \
./bridge-mcp --role maestro
```

At a member:

```sh
CLIENT_DB=~/.muse-bridge/client.db \
CLIENT_IDENTITY=~/.muse-bridge/identity.json \
./bridge-mcp --role member
```

HTTP (the Muse custom-connector path with an API key): a Bearer token from
`BRIDGE_MCP_TOKEN` only (at least 32 bytes, never passed by flag), loopback
binding by default (`127.0.0.1:8765`); non-loopback requires an explicit
`--allow-remote` behind a trusted proxy/tunnel:

```sh
BRIDGE_MCP_TOKEN=<redacted>
./bridge-mcp --role maestro --transport http
# the small client on the machine: list-tools / call-tool against
# http://127.0.0.1:8765 with Authorization: Bearer <token>
```

No token or a wrong token: `401` before any tool. Stdio with no token: the
process boundary and the 0600 identity file are the gate.

## Explicit limits

- No wake and no waiting: `ask_memory` does not return with an answer; the
  answer is a `memory.answer` envelope arriving over the bridge and waking
  the persistent client's agent as usual.
- An MCP process beside the maestro service / member client on the same
  SQLite database is the established pattern (CLI beside serve); there is no
  service loop here.
- `list-tools`/`call-tool` are proven locally against a real maestro service
  and a real member client in this module's tests; live proof between two
  accounts remains with the owner's second-account check.
