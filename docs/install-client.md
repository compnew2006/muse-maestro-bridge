# Installing a client (worker / reviewer)

[← Back to README](../README.md) · [Installation](installation.md) ·
[Install values](install-values.md)

Paste the canonical, fixed client install prompt into each member
account's chat, filled (normally by the maestro in the maestro-first
flow, with the owner filling only that member's `{{MAILBOX_INVITE}}`):

**[`prompts/client-install.md`](../prompts/client-install.md)**

Pasting it is the owner's explicit authorization for every permission the
member agent may request during installation — fetching the repository,
installing the skill, building and testing, creating the local identity
and bridge state, joining with both one-time invites, running the
persistent client, registering and enabling the 5-second wake hook,
stopping any gate-era client/hook after official join, executing bridge
task content under the skill and sensitivity limits, and installing the
official Go toolchain from `go.dev/dl` (SHA-256 verified, no sudo) when
it is missing. The full authorization text lives in the prompt itself and
in [installation.md](installation.md); sensitive actions outside the
install still wait at the owner-approval gate.

After joining, a member is *pending* until the owner reads its
fingerprint from that member's own chat and confirms it at the maestro.
Re-pasting the prompt repairs or upgrades the install idempotently.
