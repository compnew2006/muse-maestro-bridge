// Command maestro is the maestro service binary: init, roster and
// invite administration, queue/alert inspection, audit anchor and
// verification, backup/restore, retention, one-shot mailbox poll,
// and the long-running serve loop.
//
// Secrets never pass through flags or the database: the maestro
// identity lives in a 0600 file outside the repo, the mailbox token
// comes from MAESTRO_MAILBOX_TOKEN, and invite secrets are printed
// exactly once for the owner to hand over. Local CLI access is the
// trusted operator surface (actor "owner" in the audit log).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"wakilmesh/internal/maestro"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(runContext(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv))
}

const usage = `usage: maestro <command> [flags]

  init          create identity + database, register the maestro
  invite        request owner approval to invite; with --approval, issue (printed once)
  invite-revoke revoke a member's live invite (reason required)
  limits        show operating limits; --set persists owner-set caps
  update-keygen create the separate update-signing key (0600, once)
  update-public print update public key + fingerprint for install prompts
  update-sign   sign a skill/client update manifest (announce to owner)
  update-verify verify a signed update against the pinned fingerprint
  update-broadcast send the release update task to every present member
                (--source --update-fingerprint [--relay-url]
                [--respond-within 2h]; maestro deploys first, ADR-0017)
  update-status follow member announcements for a release version
  members       list the roster
  presence      roster freshness: confirmed/role, last announce/heartbeat
                with ages, present|stale|absent, running tasks
  chat-open     ask a member to open a new side chat on a topic
                (--member --topic --purpose [--task])
  team          team board members see: names, roles, presence,
                current tasks (sensitive tasks show no title or id)
  confirm       confirm a member fingerprint (owner channel)
  instant-expect record the fingerprint from the member's own reply on
                its live instant invite; matching join auto-confirms
  role          request owner approval for a role change; with --approval, execute
  rename        request owner approval to rename a member; with --approval, execute
                (--member --to --reason; old name stays reserved, keys/history kept)
  rename-release request owner approval to free a reserved old name; with
                --approval, execute (--member --reason)
  revoke        revoke a member identity (reason required, audited)
  send          seal and queue/route a maestro envelope
  queue         show unacknowledged queued mail
  hook          maestro wake adapter: silent|wake + JSON items (5s hook)
  inbox         unread local mail with payloads (woken agent reads here)
  inbox-ack     ack processed local mail (--seq N | --all)
  task-assign   assign a task to a named member, or --available queue
  tasks         list task lifecycle records   task-show  one task + results
  task-reassign reassign after decline/stuck (reason recorded)
  task-resume   return a stuck task to work
  task-resolve  settle a never-auto-retry unknown outcome
  task-cancel   cancel a task (reason recorded)
  review-open   open/top-up review for a pending result (quorum by sensitivity)
  review-decide maestro tie-break, or owner decision on repair-cap note to the maestro
  review-owner-close  owner exception close of a structurally unreviewable
                pending result (accept|reject + recorded reason; refused
                when a reviewer quorum is structurally available)
  review-replace-seat  swap an unrecorded reviewer seat (reason recorded)
  task-raise-sensitivity  raise a task to sensitive (any member may raise; parks at owner gate)
  task-lower-sensitivity  owner lowers sensitivity (listed actions cannot be lowered away)
  owner-approvals  list owner approval requests (default: pending)
  owner-approve    record owner approval (sensitive work then proceeds)
  owner-reject     record owner rejection (task cancelled)
  owner-override   relay owner intervention: pause|narrow|escalate only
  owner-resume     resume an owner pause (maestro: relayed only; owner: any)
  task-effects  list a task's effect log (proposals, decisions, approvals, confirmations)
  effects-freeze    owner freeze of sensitive effects (--scope global|member|task --subject --reason)
  effects-unfreeze  owner unfreeze of sensitive effects (same flags)
  effects-freezes   list effect freezes currently in force
  task-dispatch dispatch available-queue tasks to available members
  task-check-stuck  raise stuck tasks with the maestro
  traces        show collaboration traces (memory/handoff/review, metadata only)
  memory-stats  RoMem-lite reuse report (answers cited vs ignored)
  alerts        show open alerts        ack-alert  acknowledge one
  anchor        print + record the audit chain head for the owner chat
  audit-verify  verify the audit hash chain (optionally vs an anchor)
  backup        write a verified backup + manifest
  restore       restore a backup into a clean directory
  retention     request owner approval for manual deletion; with --approval, delete expired
  evidence-export  owner bundle for one task (0600 JSON, audited; --task --out)
  evidence-purge   request owner approval to purge one terminal task's evidence
                content (hashes/metadata remain); with --approval, execute
  evidence-policy  show finite evidence retention policy; --set persists
                owner values within bounds (--reason required, audited)
  evidence-retention preview the retention clock; --apply warns, purges
                due tasks, and sends signed deletion orders
  evidence-hold    hold one task's evidence out of retention (--reason)
  evidence-release release an evidence hold (--reason)
  evidence-orders  member deletion orders + acknowledgement state
  public-identity  print the maestro public identity JSON + fingerprint
                (for the client install prompt; public material only)
  join-mailbox  redeem a mailbox invite, token to a 0600 file
  health        check the mailbox relay
  poll          one mailbox poll + forward + alert check
  serve         run the service loop until interrupted
  file-list     artifact registry + version history (canonical home)
  file-show     one artifact + versions
  file-accept   make a version canonical (conflict accept = resolution)
  file-reject   close a non-canonical version (reason recorded)
  file-send     distribute a version (default canonical) to a member
  project-create  create a long multi-step project from a strict JSON spec
  projects        list projects with progress roll-up
  project-show    one project: steps, checkpoints, roll-up
  project-resume  crash/absence recovery: reconcile + re-offer stranded work
  project-checkpoint  record a manual progress checkpoint
  project-cancel  cancel a project (reason recorded; pending steps never start)

common flags: --db (env MAESTRO_DB), --identity (env MAESTRO_IDENTITY),
--mailbox-url (env MAESTRO_MAILBOX_URL); token env MAESTRO_MAILBOX_TOKEN.
`

type cliEnv struct {
	ctx    context.Context
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
}

func runContext(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	c := &cliEnv{ctx: ctx, stdout: stdout, stderr: stderr, getenv: getenv}
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	commands := map[string]func([]string) error{
		"init": c.cmdInit, "invite": c.cmdInvite, "invite-revoke": c.cmdInviteRevoke,
		"limits": c.cmdLimits, "update-keygen": c.cmdUpdateKeygen,
		"update-public": c.cmdUpdatePublic, "update-sign": c.cmdUpdateSign,
		"update-verify":    c.cmdUpdateVerify,
		"update-broadcast": c.cmdUpdateBroadcast, "update-status": c.cmdUpdateStatus,
		"members": c.cmdMembers, "team": c.cmdTeam,
		"presence": c.cmdPresence, "chat-open": c.cmdChatOpen,
		"confirm": c.cmdConfirm, "instant-expect": c.cmdInstantExpect, "role": c.cmdRole, "revoke": c.cmdRevoke,
		"rename": c.cmdRename, "rename-release": c.cmdRenameRelease,
		"send": c.cmdSend, "queue": c.cmdQueue, "alerts": c.cmdAlerts,
		"hook": c.cmdHook, "inbox": c.cmdInbox, "inbox-ack": c.cmdInboxAck,
		"task-assign": c.cmdTaskAssign, "tasks": c.cmdTasks,
		"task-show": c.cmdTaskShow, "task-reassign": c.cmdTaskReassign,
		"task-resume": c.cmdTaskResume, "task-resolve": c.cmdTaskResolve,
		"task-cancel": c.cmdTaskCancel, "review-open": c.cmdReviewOpen,
		"review-decide": c.cmdReviewDecide, "review-owner-close": c.cmdReviewOwnerClose, "review-replace-seat": c.cmdReviewReplaceSeat, "task-raise-sensitivity": c.cmdTaskRaiseSensitivity,
		"task-dispatch": c.cmdTaskDispatch, "task-check-stuck": c.cmdTaskCheckStuck,
		"task-effects":           c.cmdTaskEffects,
		"effects-freeze":         c.cmdEffectsFreeze(true),
		"effects-unfreeze":       c.cmdEffectsFreeze(false),
		"effects-freezes":        c.cmdEffectsFreezes,
		"task-lower-sensitivity": c.cmdTaskLowerSensitivity,
		"owner-approvals":        c.cmdOwnerApprovals,
		"owner-approve":          c.cmdOwnerDecide(true), "owner-reject": c.cmdOwnerDecide(false),
		"owner-override": c.cmdOwnerOverride, "owner-resume": c.cmdOwnerResume,
		"traces": c.cmdTraces, "memory-stats": c.cmdMemoryStats,
		"ack-alert": c.cmdAckAlert, "anchor": c.cmdAnchor,
		"audit-verify": c.cmdAuditVerify, "backup": c.cmdBackup,
		"restore": c.cmdRestore, "retention": c.cmdRetention,
		"evidence-export": c.cmdEvidenceExport, "evidence-purge": c.cmdEvidencePurge,
		"evidence-policy": c.cmdEvidencePolicy, "evidence-retention": c.cmdEvidenceRetention,
		"evidence-hold": c.cmdEvidenceHold(true), "evidence-release": c.cmdEvidenceHold(false),
		"evidence-orders": c.cmdEvidenceOrders,
		"join-mailbox":    c.cmdJoinMailbox, "health": c.cmdHealth,
		"public-identity": c.cmdPublicIdentity,
		"poll":            c.cmdPoll, "serve": c.cmdServe,
		"file-list": c.cmdFileList, "file-show": c.cmdFileShow,
		"file-accept": c.cmdFileDecide(true), "file-reject": c.cmdFileDecide(false),
		"file-send":      c.cmdFileSend,
		"project-create": c.cmdProjectCreate, "projects": c.cmdProjects,
		"project-show": c.cmdProjectShow, "project-resume": c.cmdProjectResume,
		"project-checkpoint": c.cmdProjectCheckpoint,
		"project-cancel":     c.cmdProjectCancel,
	}
	fn, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "unknown command %q\n%s", args[0], usage)
		return 2
	}
	if err := fn(args[1:]); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func (c *cliEnv) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	return fs
}

func (c *cliEnv) dbFlag(fs *flag.FlagSet) *string {
	return fs.String("db", c.getenv("MAESTRO_DB"), "maestro database path")
}

func (c *cliEnv) identityFlag(fs *flag.FlagSet) *string {
	return fs.String("identity", c.getenv("MAESTRO_IDENTITY"), "maestro identity file (0600, outside repo)")
}

func (c *cliEnv) mailboxFlag(fs *flag.FlagSet) *string {
	return fs.String("mailbox-url", c.getenv("MAESTRO_MAILBOX_URL"), "mailbox relay base URL")
}

func (c *cliEnv) openStore(path string) (*store.Store, error) {
	if path == "" {
		return nil, fmt.Errorf("--db or MAESTRO_DB is required")
	}
	return store.Open(path)
}

func loadIdentity(path string) (*protocol.Identity, error) {
	if path == "" {
		return nil, fmt.Errorf("--identity or MAESTRO_IDENTITY is required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("identity file %s is group/world accessible (%v); chmod 600 it", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return protocol.ImportIdentity(raw)
}

// mailboxClient builds the relay client, or nil when no URL is
// configured (local-only operation; mail queues durably).
func (c *cliEnv) mailboxClient(url, member string) *maestro.MailboxClient {
	if url == "" {
		return nil
	}
	return &maestro.MailboxClient{
		BaseURL: url, Member: member, Token: c.getenv("MAESTRO_MAILBOX_TOKEN"),
	}
}

func (c *cliEnv) service(dbPath, identityPath, mailboxURL string, cfg maestro.Config) (*maestro.Service, *store.Store, error) {
	st, err := c.openStore(dbPath)
	if err != nil {
		return nil, nil, err
	}
	identity, err := loadIdentity(identityPath)
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(c.stderr, nil))
	}
	sink := maestro.AlertSinkFunc(func(_ context.Context, alert store.Alert) error {
		fmt.Fprintf(c.stderr, "ALERT %s %s: %s\n", alert.Kind, alert.Member, alert.Detail)
		return nil
	})
	svc, err := maestro.NewService(st, identity, c.mailboxClient(mailboxURL, identity.Member()), cfg, sink)
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	return svc, st, nil
}

func (c *cliEnv) cmdInit(args []string) error {
	fs := c.flags("init")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	name := fs.String("name", "maestro", "maestro member name")
	skill := fs.String("skill", "", "installed skill version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dbPath == "" || *identityPath == "" {
		return fmt.Errorf("init requires --db and --identity")
	}
	if !protocol.ValidMemberName(*name) {
		return fmt.Errorf("invalid maestro name %q: want 1..64 bytes of [a-z0-9-], starting with a letter or digit (member names double as mailbox names)", *name)
	}
	if _, err := os.Stat(*identityPath); err == nil {
		return fmt.Errorf("identity file %s already exists; keeping the existing file instead of overwriting", *identityPath)
	}
	identity, err := protocol.GenerateIdentity(*name, protocol.RoleMaestro)
	if err != nil {
		return err
	}
	exported, err := identity.ExportPrivate()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*identityPath), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(*identityPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(exported); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now().UTC()
	if _, err := st.RegisterMember(identity.Public(), *skill, nil, "owner", now); err != nil {
		return err
	}
	// The owner installs the maestro and reads this fingerprint in
	// the install chat: that channel is the confirmation (ADR-0006).
	if err := st.ConfirmFingerprint(*name, identity.Fingerprint(), "owner", now); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "maestro %s initialized\nfingerprint: %s\nidentity: %s (0600, keep outside the repo)\ndatabase: %s\n",
		*name, identity.Fingerprint(), *identityPath, *dbPath)
	fmt.Fprintln(c.stdout, "pin this fingerprint in the client install prompt")
	return nil
}

func (c *cliEnv) cmdInvite(args []string) error {
	fs := c.flags("invite")
	dbPath := c.dbFlag(fs)
	member := fs.String("member", "", "member name the invite is bound to")
	role := fs.String("role", "worker", "role the invite grants")
	ttl := fs.Duration("ttl", 4*time.Hour, "invite lifetime (max 24h)")
	reason := fs.String("reason", "", "why invite (required for a request, recorded)")
	instant := fs.Bool("instant", false, "instant join: auto-confirm on fingerprint match (ADR-0015)")
	approval := fs.String("approval", "", "approved approval id to execute (see owner-approvals)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now().UTC()
	if *approval == "" {
		if *member == "" {
			return fmt.Errorf("--member is required")
		}
		req, err := st.RequestInviteWithOptions(*member, protocol.Role(*role), *ttl,
			store.InviteOptions{Instant: *instant},
			"maestro", *reason, now)
		if err != nil {
			return err
		}
		alertApprovalRequest(st, req)
		fmt.Fprintf(c.stdout, "invite for %s waits for owner approval %s; after owner-approve, run invite --approval %s\n",
			*member, req.ID, req.ID)
		printApproval(c, req)
		return nil
	}
	issued, err := st.IssueApprovedInvite(*approval, "maestro", now)
	if err != nil {
		return err
	}
	_, _ = st.ClearAlerts("owner_approval_needed:"+*approval, issued.Member, now)
	fmt.Fprintf(c.stderr, "warning: the invite secret below is shown once; hand it to the owner for the install prompt, never log or store it\n")
	fmt.Fprintf(c.stdout, "member: %s\nrole: %s\nexpires: %s\ninvite: %s\n",
		issued.Member, issued.Role, issued.ExpiresAt.Format(time.RFC3339), issued.Secret)
	return nil
}

func (c *cliEnv) cmdMembers(args []string) error {
	fs := c.flags("members")
	dbPath := c.dbFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	members, err := st.ListMembers()
	if err != nil {
		return err
	}
	for _, m := range members {
		state := "pending-confirmation"
		if m.Confirmed {
			state = "confirmed"
		}
		if m.Revoked {
			state = "revoked"
		}
		lastSeen := "never"
		if m.LastSeenAt != nil {
			lastSeen = m.LastSeenAt.Format(time.RFC3339)
		}
		fmt.Fprintf(c.stdout, "%s role=%s default=%s %s skill=%s last_seen=%s fingerprint=%s\n",
			m.Name, m.CurrentRole, m.DefaultRole, state, m.SkillVersion, lastSeen, m.Fingerprint)
	}
	printAliases(c, st)
	return nil
}

func (c *cliEnv) cmdConfirm(args []string) error {
	fs := c.flags("confirm")
	dbPath := c.dbFlag(fs)
	member := fs.String("member", "", "member name")
	fingerprint := fs.String("fingerprint", "", "fingerprint read from the member's own chat")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *member == "" || *fingerprint == "" {
		return fmt.Errorf("--member and --fingerprint are required")
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.ConfirmFingerprint(*member, *fingerprint, "owner", time.Now().UTC()); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "%s fingerprint confirmed\n", *member)
	return nil
}

// cmdInstantExpect records the fingerprint from the member's own
// reply in the owner's chat on its live instant invite. The join
// announcement matching it auto-confirms in the join transaction;
// a mismatch does not accept the join visibly (ADR-0015).
func (c *cliEnv) cmdInstantExpect(args []string) error {
	fs := c.flags("instant-expect")
	dbPath := c.dbFlag(fs)
	member := fs.String("member", "", "member name")
	fingerprint := fs.String("fingerprint", "", "fingerprint from the member's own reply")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *member == "" || *fingerprint == "" {
		return fmt.Errorf("--member and --fingerprint are required")
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.ExpectInstantFingerprint(*member, *fingerprint, "maestro", time.Now().UTC()); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "%s expected fingerprint recorded; matching join auto-confirms\n", *member)
	return nil
}

func (c *cliEnv) cmdRole(args []string) error {
	fs := c.flags("role")
	dbPath := c.dbFlag(fs)
	member := fs.String("member", "", "member name")
	role := fs.String("role", "", "new role")
	reason := fs.String("reason", "", "reason (required, audited)")
	isDefault := fs.Bool("default", false, "change the default role instead of current")
	approval := fs.String("approval", "", "approved approval id to execute (see owner-approvals)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now().UTC()
	if *approval == "" {
		if *member == "" || *role == "" {
			return fmt.Errorf("--member and --role are required")
		}
		req, err := st.RequestRoleChange(*member, protocol.Role(*role), *isDefault, "maestro", *reason, now)
		if err != nil {
			return err
		}
		alertApprovalRequest(st, req)
		fmt.Fprintf(c.stdout, "role change for %s waits for owner approval %s; after owner-approve, run role --approval %s\n",
			*member, req.ID, req.ID)
		printApproval(c, req)
		return nil
	}
	updated, err := st.ExecuteRoleChange(*approval, "maestro", now)
	if err != nil {
		return err
	}
	_, _ = st.ClearAlerts("owner_approval_needed:"+*approval, updated.Name, now)
	fmt.Fprintf(c.stdout, "%s role=%s default=%s\n", updated.Name, updated.CurrentRole, updated.DefaultRole)
	return nil
}

func (c *cliEnv) cmdRevoke(args []string) error {
	fs := c.flags("revoke")
	dbPath := c.dbFlag(fs)
	member := fs.String("member", "", "member name")
	reason := fs.String("reason", "", "reason (required, audited)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *member == "" {
		return fmt.Errorf("--member is required")
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.RevokeMember(*member, "owner", *reason, time.Now().UTC()); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "%s revoked\n", *member)
	return nil
}

func (c *cliEnv) cmdSend(args []string) error {
	fs := c.flags("send")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	to := fs.String("to", "", "recipient member")
	typ := fs.String("type", "task.assign", "message type")
	task := fs.String("task", "", "task id (required for task/review types)")
	scope := fs.String("scope", "pairwise", "scope: private|pairwise|subteam")
	payload := fs.String("payload", "", "payload text (sealed to the recipient)")
	idempotencyKey := fs.String("idempotency-key", "", "retry-safe idempotency key (same key+content = duplicate, no second copy)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *to == "" {
		return fmt.Errorf("--to is required")
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	env, duplicate, err := svc.SendAsMaestro(c.ctx, *to, protocol.MessageType(*typ), *task,
		protocol.Scope(*scope), *idempotencyKey, []byte(*payload))
	if err != nil {
		return err
	}
	if duplicate {
		fmt.Fprintf(c.stdout, "duplicate %s to %s (%s) (already queued, no second copy)\n", env.ID, env.To, env.Type)
		return nil
	}
	fmt.Fprintf(c.stdout, "queued %s to %s (%s)\n", env.ID, env.To, env.Type)
	return nil
}

func (c *cliEnv) cmdQueue(args []string) error {
	fs := c.flags("queue")
	dbPath := c.dbFlag(fs)
	member := fs.String("member", "", "only this recipient (default: all depths)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if *member == "" {
		depths, total, err := st.QueueDepths()
		if err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "unacked total: %d\n", total)
		for name, depth := range depths {
			fmt.Fprintf(c.stdout, "%s: %d\n", name, depth)
		}
		return nil
	}
	items, err := st.PendingFor(*member, 100)
	if err != nil {
		return err
	}
	for _, item := range items {
		fmt.Fprintf(c.stdout, "#%d %s %s %s->%s task=%s status=%s attempts=%d enqueued=%s",
			item.Seq, item.Envelope.ID, item.Envelope.Type,
			item.Envelope.From, item.Envelope.To, item.Envelope.TaskID,
			item.Status, item.Attempts, item.EnqueuedAt.Format(time.RFC3339))
		if item.LastError != "" {
			fmt.Fprintf(c.stdout, " last_error=%q", item.LastError)
		}
		fmt.Fprintln(c.stdout)
	}
	return nil
}

func (c *cliEnv) cmdAlerts(args []string) error {
	fs := c.flags("alerts")
	dbPath := c.dbFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	alerts, err := st.ListAlerts(true)
	if err != nil {
		return err
	}
	if len(alerts) == 0 {
		fmt.Fprintln(c.stdout, "no open alerts")
		return nil
	}
	for _, a := range alerts {
		fmt.Fprintf(c.stdout, "#%d %s %s %s %s\n",
			a.ID, a.CreatedAt.Format(time.RFC3339), a.Kind, a.Member, a.Detail)
	}
	return nil
}

func (c *cliEnv) cmdAckAlert(args []string) error {
	fs := c.flags("ack-alert")
	dbPath := c.dbFlag(fs)
	id := fs.Int64("id", 0, "alert id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.AckAlert(*id, "owner", time.Now().UTC()); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "alert %d acknowledged\n", *id)
	return nil
}

func (c *cliEnv) cmdAnchor(args []string) error {
	fs := c.flags("anchor")
	dbPath := c.dbFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	head, err := st.AuditHead()
	if err != nil {
		return err
	}
	if err := st.RecordAnchorExport(head, "owner", time.Now().UTC()); err != nil {
		return err
	}
	_, _ = st.ClearAlerts("anchor_due", "", time.Now().UTC())
	raw, err := json.Marshal(head)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, string(raw))
	fmt.Fprintln(c.stderr, "copy this anchor outside the maestro (owner chat); it makes audit later changes visible")
	return nil
}

func (c *cliEnv) cmdAuditVerify(args []string) error {
	fs := c.flags("audit-verify")
	dbPath := c.dbFlag(fs)
	anchor := fs.String("anchor", "", "external anchor as seq:hash")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.VerifyAudit(); err != nil {
		return err
	}
	head, err := st.AuditHead()
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "audit chain ok, head seq=%d hash=%s\n", head.Seq, head.Hash)
	if *anchor != "" {
		parts := strings.SplitN(*anchor, ":", 2)
		if len(parts) != 2 {
			return fmt.Errorf("--anchor must be seq:hash")
		}
		seq, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return fmt.Errorf("--anchor seq: %w", err)
		}
		if err := st.VerifyAnchor(store.Anchor{Seq: seq, Hash: parts[1]}); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "anchor seq=%d verified\n", seq)
	}
	return nil
}

func (c *cliEnv) cmdBackup(args []string) error {
	fs := c.flags("backup")
	dbPath := c.dbFlag(fs)
	out := fs.String("out", "", "backup file path (must not exist)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return fmt.Errorf("--out is required")
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	manifest, err := st.Backup(*out, time.Now().UTC())
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, string(raw))
	return nil
}

func (c *cliEnv) cmdRestore(args []string) error {
	fs := c.flags("restore")
	backup := fs.String("backup", "", "backup file path")
	destDir := fs.String("dest-dir", "", "clean destination directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *backup == "" || *destDir == "" {
		return fmt.Errorf("--backup and --dest-dir are required")
	}
	manifest, err := store.RestoreBackup(*backup, *destDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "restored %s to %s (members=%d queue_pending=%d audit_entries=%d anchor_seq=%d)\n",
		manifest.DBFile, filepath.Join(*destDir, "maestro.db"),
		manifest.Members, manifest.QueuePending, manifest.AuditEntries, manifest.AuditAnchor.Seq)
	return nil
}

// cmdTraces prints the collaboration-trace log (RoMem-lite):
// memory exchanges and handoff/review edges, metadata only.
func (c *cliEnv) cmdTraces(args []string) error {
	fs := c.flags("traces")
	dbPath := c.dbFlag(fs)
	after := fs.Int64("after", 0, "only traces after this seq")
	limit := fs.Int("limit", 100, "max traces to show")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	traces, err := st.ListTraces(*after, *limit)
	if err != nil {
		return err
	}
	for _, tr := range traces {
		fmt.Fprintf(c.stdout, "#%d %s %s %s->%s envelope=%s task=%s scope=%s",
			tr.Seq, tr.At.Format(time.RFC3339), tr.Kind, tr.From, tr.To,
			tr.EnvelopeID, tr.TaskID, tr.Scope)
		if tr.RefEnvelopeID != "" {
			fmt.Fprintf(c.stdout, " cites=%s", tr.RefEnvelopeID)
		}
		fmt.Fprintln(c.stdout)
	}
	return nil
}

// cmdMemoryStats prints the RoMem-lite reuse report: scoped
// answers cited in later work vs ignored (ADR-0002: measure before
// building insight distillation).
func (c *cliEnv) cmdMemoryStats(args []string) error {
	fs := c.flags("memory-stats")
	dbPath := c.dbFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	stats, err := st.MemoryReuseStats()
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout,
		"asks=%d answers=%d refusals=%d citations=%d reused_answers=%d ignored_answers=%d unmatched_citations=%d scope_breach_citations=%d\n",
		stats.Asks, stats.Answers, stats.Refusals, stats.Citations,
		stats.ReusedAnswers, stats.IgnoredAnswers, stats.UnmatchedCitations, stats.ScopeBreachCitations)
	return nil
}

func (c *cliEnv) cmdRetention(args []string) error {
	fs := c.flags("retention")
	dbPath := c.dbFlag(fs)
	ackedDays := fs.Int("acked-queue-days", 0, "operational: delete acked non-task queue mail older than N days (0=keep; task evidence is evidence-policy)")
	dedupDays := fs.Int("dedup-days", 0, "delete dedup keys older than N days (0=keep)")
	invitesDays := fs.Int("invites-days", 0, "delete dead invites older than N days (0=keep)")
	auditDays := fs.Int("audit-days", 0, "delete audit prefix older than N days (0=keep)")
	tracesDays := fs.Int("traces-days", 0, "delete collaboration traces older than N days (0=keep)")
	approval := fs.String("approval", "", "approved approval id to execute (see owner-approvals)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	days := func(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }
	now := time.Now().UTC()
	if *approval == "" {
		req, err := st.RequestRetention(store.RetentionPolicy{
			AckedQueue: days(*ackedDays), Dedup: days(*dedupDays),
			Invites: days(*invitesDays), Audit: days(*auditDays), Traces: days(*tracesDays),
		}, "maestro", now)
		if err != nil {
			return err
		}
		alertApprovalRequest(st, req)
		fmt.Fprintf(c.stdout, "manual retention deletion waits for owner approval %s; after owner-approve, run retention --approval %s\n",
			req.ID, req.ID)
		printApproval(c, req)
		return nil
	}
	result, err := st.ExecuteRetentionApproval(*approval, "maestro", now)
	if err != nil {
		return err
	}
	_, _ = st.ClearAlerts("owner_approval_needed:"+*approval, "retention", now)
	fmt.Fprintf(c.stdout, "deleted %d records (queue=%d dedup=%d invites=%d audit=%d traces=%d)\n",
		result.QueueDeleted+result.DedupDeleted+result.InvitesDeleted+result.AuditDeleted+result.TracesDeleted,
		result.QueueDeleted, result.DedupDeleted, result.InvitesDeleted, result.AuditDeleted, result.TracesDeleted)
	if result.Checkpoint != nil {
		fmt.Fprintf(c.stdout, "audit checkpoint seq=%d hash=%s\n",
			result.Checkpoint.Seq, result.Checkpoint.Hash)
	}
	return nil
}

// cmdPublicIdentity prints the maestro's public identity JSON for
// the client install prompt, with the fingerprint to pin on
// stderr. Public material only; the private identity never leaves
// this account.
func (c *cliEnv) cmdPublicIdentity(args []string) error {
	fs := c.flags("public-identity")
	identityPath := c.identityFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	identity, err := loadIdentity(*identityPath)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(identity.Public(), "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, string(raw))
	fmt.Fprintf(c.stderr, "fingerprint: %s\npin this fingerprint in the client install prompt\n",
		identity.Fingerprint())
	return nil
}

func (c *cliEnv) cmdJoinMailbox(args []string) error {
	fs := c.flags("join-mailbox")
	mailboxURL := c.mailboxFlag(fs)
	member := fs.String("member", "", "member name joining the mailbox")
	tokenOut := fs.String("token-out", "", "file to write the mailbox token to (0600)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *mailboxURL == "" || *member == "" || *tokenOut == "" {
		return fmt.Errorf("--mailbox-url, --member and --token-out are required")
	}
	invite := c.getenv("MAESTRO_MAILBOX_INVITE")
	if invite == "" {
		return fmt.Errorf("MAESTRO_MAILBOX_INVITE env is required (invite secrets never pass through flags)")
	}
	token, err := maestro.JoinMailbox(c.ctx, *mailboxURL, *member, invite, nil)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*tokenOut), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(*tokenOut, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "mailbox token for %s written to %s (0600)\n", *member, *tokenOut)
	return nil
}

func (c *cliEnv) cmdHealth(args []string) error {
	fs := c.flags("health")
	mailboxURL := c.mailboxFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *mailboxURL == "" {
		return fmt.Errorf("--mailbox-url or MAESTRO_MAILBOX_URL is required")
	}
	client := &maestro.MailboxClient{BaseURL: *mailboxURL}
	if err := client.Health(c.ctx); err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, "mailbox ok")
	return nil
}

func (c *cliEnv) cmdPoll(args []string) error {
	fs := c.flags("poll")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *mailboxURL == "" {
		return fmt.Errorf("poll requires --mailbox-url or MAESTRO_MAILBOX_URL")
	}
	if c.getenv("MAESTRO_MAILBOX_TOKEN") == "" {
		return fmt.Errorf("poll requires MAESTRO_MAILBOX_TOKEN env")
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	result, err := svc.PollMailbox(c.ctx)
	if err != nil {
		return err
	}
	forwarded, err := svc.ForwardPending(c.ctx)
	if err != nil {
		return err
	}
	raised, err := svc.CheckAlerts(c.ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "received=%d joined=%d routed=%d duplicates=%d rejected=%d forwarded=%d alerts_raised=%d\n",
		result.Received, result.Joined, result.Routed, result.Duplicates,
		result.Rejected, result.Forwarded+forwarded, len(raised))
	return nil
}

func (c *cliEnv) cmdServe(args []string) error {
	fs := c.flags("serve")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	pollInterval := fs.Duration("poll-interval", 5*time.Second, "mailbox poll interval")
	absence := fs.Duration("absence-threshold", 10*time.Minute, "member absence alert threshold")
	queueThreshold := fs.Int("queue-threshold", 50, "queue depth alert threshold per member")
	backupDir := fs.String("backup-dir", "", "scheduled backup directory (empty=manual only)")
	backupInterval := fs.Duration("backup-interval", 24*time.Hour, "scheduled backup interval")
	backupKeep := fs.Int("backup-keep", 7, "backups to keep")
	anchorInterval := fs.Duration("anchor-interval", 24*time.Hour, "audit anchor export cadence")
	auditRetentionDays := fs.Int("audit-retention-days", 0, "operational audit retention days (0=keep; evidence content is evidence-policy, finite by default)")
	ackedRetentionDays := fs.Int("acked-retention-days", 0, "operational acked non-task queue retention days (0=keep; task evidence is evidence-policy)")
	tracesRetentionDays := fs.Int("traces-retention-days", 0, "operational trace retention days (0=keep; evidence content is evidence-policy)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := maestro.Config{
		PollInterval: *pollInterval, AbsenceThreshold: *absence,
		QueueDepthThreshold: *queueThreshold, AnchorInterval: *anchorInterval,
		BackupDir: *backupDir, BackupKeep: *backupKeep,
		Retention: store.RetentionPolicy{
			Audit:      time.Duration(*auditRetentionDays) * 24 * time.Hour,
			AckedQueue: time.Duration(*ackedRetentionDays) * 24 * time.Hour,
			Traces:     time.Duration(*tracesRetentionDays) * 24 * time.Hour,
		},
	}
	if *backupDir != "" {
		cfg.BackupInterval = *backupInterval
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	if *mailboxURL == "" {
		fmt.Fprintln(c.stderr, "warning: no mailbox configured; serving local-only, mail queues durably")
	}
	return svc.Run(c.ctx)
}
