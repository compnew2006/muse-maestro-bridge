# Installation

[← Back to README](../README.md)

## Installing: maestro first, then members

The two fixed install prompts are the only launch path. Re-pasting a
prompt repairs or upgrades the existing install idempotently; placeholders
in `{{...}}` are filled before pasting, and no secret or real invite is
ever committed to this repository — invites are delivered in chat only
and never saved to memory, files, or logs.

**Recommended flow — install on the maestro first.** Paste the maestro
prompt (linked below) into the maestro account's chat, filled with the repo
source, team roster, mailbox URL, and the maestro's one-time mailbox
invite. The maestro installs the service, skill, separate update key, and
operating limits; generates each member's protocol invite; and then
replies that it is **installed completely**, together with a **filled,
ready-to-paste client install prompt for each member** — repo source and
commit, member name/role/capabilities, mailbox URL, maestro public
identity JSON and fingerprint, update public key JSON and fingerprint,
that member's fresh protocol invite, skill version, and quiet hours/caps.
The only placeholder left for the owner is `{{MAILBOX_INVITE}}`, because
the maestro does not generate mailbox invites: the owner seeds that
invite in the mailbox and fills it in before pasting. Each filled client
prompt carries the owner's authorization for every permission the client
may request during installation, including installing the official Go
toolchain if it is missing (see below).

**Client authorization, in full.** Pasting the client prompt is the
owner's explicit authorization for the member agent to: fetch the private
repository (with a repository-access decision from the owner if the
account has no connected GitHub — connect GitHub, temporarily make the
repo public on the owner's order, or receive a copy through the owner's
channel; never an unknown mirror); install the skill; build and run the
tests; create the local identity and bridge state under `~/.muse-bridge/`
(0700, sensitive files 0600); join with both one-time invites via
session-only environment variables; run the persistent client; write,
register, dry-run, and enable the 5-second wake hook; stop the gate-era
client/hook after official join so receipt-only behavior cannot survive;
and execute bridge task content under the skill and sensitivity limits —
not wake receipts only. It also explicitly authorizes **installing the
official Go toolchain when missing**: the release matching `go.mod`
(currently `go 1.26.0`), downloaded only from `go.dev/dl`, SHA-256
verified against the official published checksum before unpacking, into
`~/go` (binary at `~/go/bin/go`), no sudo, no unofficial mirrors — then
continuing the install with the same invites. Sensitive actions outside
the install itself still wait at the owner-approval gate.

After a member joins it is *pending*: the owner reads its fingerprint from
that member's own chat and confirms it at the maestro. No sensitive work
is assigned to, or accepted by, an unconfirmed member.

## The two install prompts

- **Maestro:** [install-maestro.md](install-maestro.md) — flow and the
  canonical paste-ready prompt in
  [`prompts/maestro-install.md`](../prompts/maestro-install.md).
- **Client (each member):** [install-client.md](install-client.md) — flow
  and the canonical paste-ready prompt in
  [`prompts/client-install.md`](../prompts/client-install.md).
- **Every install value:** [install-values.md](install-values.md) — where
  each value comes from, who generates it, how it is delivered safely,
  and what is secret.
