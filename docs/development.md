# Repository layout, build, and test

[← Back to README](../README.md)

## Repository layout

```text
cmd/maestro/          maestro CLI (init, invite, members, confirm, serve, ...)
cmd/client/           member client CLI (init, join, serve, hook, send, ...)
cmd/relay/            self-hosted mailbox relay (serve, seed-invite, revoke, rename)
internal/protocol/    signed, payload-encrypted envelope; identity; invites
internal/store/       maestro SQLite store: roster, queue, audit, traces,
                      tasks, reviews, gates, files, projects, limits
internal/maestro/     maestro service: mailbox routing, lifecycle, drills
internal/client/      member client: durable queue, wake claim, load caps,
                      quiet hours, announce/heartbeat, peer pinning
internal/mailbox/     shared mailbox transport client (both roles) + push Watch
internal/relay/       relay server: Worker contract + WebSocket push (ADR-0014)
deploy/               relay systemd unit, nginx example, migration guide
internal/memory/      RoMem-lite payload shapes and scope rules
internal/task/        task/review payload shapes and lifecycle rules
internal/files/       file manifest/chunk shapes, chunking, hash assembly
internal/update/      signed update manifests, verify, downgrade/rollback
internal/mcp/         MCP interface for an awake agent (separate module;
                      official Go MCP SDK confined here) + bridge-mcp cmd
mailbox/              hardened Cloudflare Worker mailbox (legacy/rollback) +
                      node tests + deploy/rollback guide
prompts/              the two fixed install prompts (canonical copies)
skill/wakilmesh/    the unified team skill (wakilmesh/1.24.0)
docs/adr/             architecture decision records 0001-0017
docs/examples/        ready-to-use example task prompts (software, video,
                      YouTube channels, e-commerce) with sensitivity gates
sidecar/              DSPy learning sidecar (maestro-only, offline
                      experiment; see sidecar/README.md)
docs/superpowers/     design spec and implementation plan (Tasks 0-13) —
                      historical record, kept as written (in Arabic); the
                      living documents above are the English source of truth
docs/*.md             split documentation: installation, install values,
                      architecture/status, security, development, DSPy
threat-model.md       threat model and trust root (in docs/)
prototype/            throwaway double-gate prototypes, kept as reference
                      and rollback copies; not the product
GLOSSARY.md           official terminology, one meaning per term
HANDOFF.md            execution record: English status summary on top, then
                      the historical log as written (in Arabic)
```

Architecture decisions: `adr/0001-custom-bridge-not-a2a.md` (light
custom bridge, borrow A2A message shapes, no NATS),
`0002-romem-lite-memory.md`, `0003-wake-mechanism.md` (5-second hook over
a durable queue, proven live), `0004-go-stack.md` (Go 1.26,
standard-library-first), `0005-transport.md` (owner-owned Worker mailbox,
proven live), `0006-trust-root.md` (identity, owner intervention, signed
updates, and the owner-approved sensitive-action list),
`0007-dspy-learning-sidecar.md` (offline template-learning experiment),
`0008-agent-contract-protocol.md` (per-task contract, structured error
codes, executable verification gate, false-commit log).

## Build and test

Go 1.26 (matching `go.mod`), standard-library-first, one static binary per
role. On the current development machine the toolchain is at
`~/go/bin/go` and not on `PATH`; use plain `go` where it is.

```sh
cd ~/workspace/wakilmesh
~/go/bin/go build ./...
~/go/bin/go vet ./...
~/go/bin/go test ./...
~/go/bin/gofmt -l .          # must print nothing
# MCP module (separate; SDK dependency confined there):
cd internal/mcp && ~/go/bin/go build ./... && ~/go/bin/go vet ./... && ~/go/bin/go test ./...
# Hardened mailbox Worker:
node --test mailbox/worker.test.mjs
```

Running the maestro: `maestro init`, then `maestro serve`; export its
public identity and update-key fingerprint for client prompts with
`maestro public-identity` and `maestro update-public`. Running a member:
`client init` (pins the maestro and update-key fingerprints), then
`client join-mailbox` and `client join` (invites from session environment
variables), then `client serve`, with a 5-second hook running
`client hook` for wake. Either binary with no command prints usage.
Secrets come from 0600 files and environment variables only — never from
flags, the database, memory, or this repository. In practice, install
through the install prompts rather than by hand.

## Cutting a release and rolling it out (ADR-0017)

Every release bumps the skill version (even a wording-only one), so
each member's announcement proves the rollout. The maestro rolls it
out on its own initiative — the owner is not the relay:

1. Merge the release PR after independent review, tag `vX.Y.Z`, and
   publish the release from the official source.
2. **Deploy the maestro binary first** (keep the previous binary as
   `.prev`, verify the download checksum, restart `maestro serve`,
   check relay health and presence).
3. Sign the update manifest and **publish it at the official
   source** (release asset next to the binaries), so members can
   fetch it for `client update-verify`; announce it to the owner.
   Complete invocation:
   `maestro update-sign --update-key ~/.muse-bridge/maestro-update-key.json
   --kind skill --version wakilmesh/X.Y.Z --artifact
   SKILL.md=<path> --artifact
   client-linux-amd64=<path> --out wakilmesh-X.Y.Z-manifest.json`
   — the manifest covers the skill and the client binary members
   install, and is uploaded as a release asset with that name.
4. Send the team their update tasks over the bridge:
   `maestro update-broadcast --source <official release URL>
   --manifest-url <published manifest asset URL>
   --update-key ~/.muse-bridge/maestro-update-key.json
   --update-fingerprint <from maestro update-public>` — the
   command fetches the published manifest and refuses to
   broadcast unless its Ed25519 signature verifies against the
   update key, it names this version, carries that fingerprint,
   is unexpired beyond the accept window, and covers exactly
   SKILL.md and client-linux-amd64, so a release published without its
   manifest cannot reach members (v1.23.0 lesson). (the relay
   address defaults to `--mailbox-url`; `--respond-within` defaults
   to 2h). The command refuses a version the running maestro does
   not carry, reports members already current, and reports members
   not present as skipped — re-run it when they return; task ids
   are deterministic, so a re-run never duplicates.
5. Follow `maestro update-status` until every member announces the
   new skill version. A member who does not accept by the deadline
   raises `release_update_overdue`; only then does the owner get
   involved, with a nudge in that member's own chat.
6. Record the rollout state (who announced, who is pending and
   since when) in `HANDOFF.md`.
