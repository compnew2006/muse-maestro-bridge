package maestro

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
)

// Release update broadcast (owner order 2026-12-15, ADR-0017):
// with every new release the maestro updates the team on its own
// initiative — the owner is not the relay for version news. The
// order of operations is fixed and partly enforced here:
//
//  1. The maestro deploys its own new binary first. This command
//     refuses any version other than the running maestro's
//     CurrentSkillVersion, so a broadcast for a release the
//     maestro itself is not running yet cannot go out.
//  2. The maestro then sends one update task to every present
//     member still announcing an older skill, over the bridge,
//     carrying the official source, the published
//     signed-manifest address, the update-key fingerprint
//     to verify against, and the relay address the member
//     already uses. Task ids are deterministic per member and
//     version, so re-running the broadcast is a safe retry that
//     never queues a second copy.
//  3. The maestro follows each member's announcement of the new
//     skill version (update-status). A member who has not even
//     accepted by the task deadline raises one
//     release_update_overdue alert in CheckAlerts — that alert,
//     and only that, is the escalation to the owner. A member
//     who accepted and is working is responding; the stuck-task
//     rules cover silence from there.
//
// Members who are not present get no task yet (named mail to an
// absent member would sit unseen); the broadcast reports them as
// skipped_not_present and the maestro re-runs the same command
// when they return — the deterministic ids make that free.
//
// The routine update inside these bounds — official source,
// signed manifest verified against the pinned update key whose
// fingerprint the task carries, no new permission, role, or
// secret — is covered by the owner's standing order of
// 2026-12-15, so the task is normal sensitivity. Anything
// outside the bounds (a different source, a fingerprint that
// does not match the pin, a rollback, a key change) stops and
// returns to the owner gate; the brief says so.

// DefaultReleaseUpdateRespondWithin is the clear deadline a
// present member has to accept the update task (or announce the
// new version) before the maestro escalates to the owner. Two
// hours is generous for a member that wakes in seconds to
// minutes and may be finishing a running task first.
const DefaultReleaseUpdateRespondWithin = 2 * time.Hour

const (
	minReleaseUpdateRespondWithin = 15 * time.Minute
	maxReleaseUpdateRespondWithin = 7 * 24 * time.Hour
	releaseUpdateTaskPrefix       = "wakilmesh-update-"
	releaseUpdateOverdueAlert     = "release_update_overdue"
)

// ReleaseUpdateParams is one broadcast. Version defaults to the
// running maestro's skill version and must equal it (maestro
// first). Source is the official release source: an https URL
// or a repo:<owner>/<repo>@<rev>:<path> locator. The validators
// refuse credentials in the userinfo, query, and fragment; a
// secret embedded in the path itself is the operator's to keep
// out — the brief repeats the source to every recipient. UpdateFingerprint is the update-key fingerprint
// members verify the signed manifest against (public material,
// from `maestro update-public`). RelayURL is the team's relay
// address, repeated in the brief so the member can confirm it
// is still talking to the same relay after updating.
type ReleaseUpdateParams struct {
	Version           string
	Source            string
	ManifestURL       string
	UpdateFingerprint string
	RelayURL          string
	RespondWithin     time.Duration
}

// ReleaseUpdateOutcome is one member's broadcast result. Action
// is assigned, already_sent (deterministic task already
// existed; safe retry), already_current, or
// skipped_not_present.
type ReleaseUpdateOutcome struct {
	Member    string
	Announced string
	Presence  PresenceState
	Action    string
	TaskID    string
	Deadline  *time.Time
}

// ReleaseUpdateTaskID is the deterministic update task id for a
// member and version, e.g. wakilmesh-update-member-b-1-23-0.
func ReleaseUpdateTaskID(member, version string) string {
	parts, ok := protocol.ParseSkillVersion(version)
	if !ok {
		return releaseUpdateTaskPrefix + member
	}
	return fmt.Sprintf("%s%s-%d-%d-%d", releaseUpdateTaskPrefix,
		member, parts[0], parts[1], parts[2])
}

// parseReleaseUpdateTaskID reverses ReleaseUpdateTaskID. Member
// names may contain hyphens and digits, so the version is read
// from the last three segments.
func parseReleaseUpdateTaskID(id string) (member, version string, ok bool) {
	rest, found := strings.CutPrefix(id, releaseUpdateTaskPrefix)
	if !found {
		return "", "", false
	}
	segments := strings.Split(rest, "-")
	if len(segments) < 4 {
		return "", "", false
	}
	nums := segments[len(segments)-3:]
	for _, n := range nums {
		if _, err := strconv.Atoi(n); err != nil {
			return "", "", false
		}
	}
	member = strings.Join(segments[:len(segments)-3], "-")
	if member == "" {
		return "", "", false
	}
	return member, "wakilmesh/" + strings.Join(nums, "."), true
}

func validReleaseSource(source string) error {
	if source == "" || len(source) > 512 ||
		strings.ContainsAny(source, " \t\r\n") {
		return fmt.Errorf("maestro: --source must be the official release source (https URL or repo: locator, no credentials)")
	}
	if strings.HasPrefix(source, "repo:") {
		if strings.Contains(source, "..") || strings.Count(source, "@") != 1 {
			return fmt.Errorf("maestro: bad repo: source %q", source)
		}
		rest := strings.TrimPrefix(source, "repo:")
		owner, rest, ok1 := strings.Cut(rest, "/")
		repo, rest, ok2 := strings.Cut(rest, "@")
		rev, path, ok3 := strings.Cut(rest, ":")
		if !ok1 || !ok2 || !ok3 || owner == "" || repo == "" ||
			rev == "" || path == "" || strings.HasPrefix(path, "/") ||
			strings.ContainsAny(source, "?#") {
			return fmt.Errorf("maestro: bad repo: source %q (want repo:<owner>/<repo>@<rev>:<path>)", source)
		}
		return nil
	}
	u, err := url.Parse(source)
	if err != nil || u.Scheme != "https" || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		!PublicHost(u.Hostname()) {
		return fmt.Errorf("maestro: --source must be a public https URL without credentials, query, or fragment (or a repo: locator)")
	}
	return nil
}

// validManifestURL: the signed manifest must already be
// published at an https address members can fetch; a broadcast
// without one sent members to a release they rightly refused
// to install (v1.23.0, 2026-12-15).
func validManifestURL(manifest string) error {
	if len(manifest) > 512 {
		return fmt.Errorf("maestro: --manifest-url is too long")
	}
	u, err := url.Parse(manifest)
	if err != nil || u.Scheme != "https" || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("maestro: --manifest-url must be the published signed manifest https address without credentials, query, or fragment; sign it with maestro update-sign and publish it at the official source before broadcasting")
	}
	if !PublicHost(u.Hostname()) {
		return fmt.Errorf("maestro: --manifest-url host %q is not reachable by members", u.Hostname())
	}
	return nil
}

// PublicHost reports whether a host literal is a public name or
// address members could fetch: no localhost names, loopback,
// private, link-local, multicast, unspecified, or CGNAT space.
func PublicHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.Contains(host, "%") {
		return false
	}
	// Numeric host forms other than dotted-quad (2130706433,
	// 127.1, 0177.0.0.1, 0x7f000001) resolve as loopback in
	// member-side tools even though Go's resolver refuses them.
	if ip := net.ParseIP(host); ip == nil {
		numeric := true
		for _, r := range host {
			if (r < '0' || r > '9') && r != '.' && r != 'x' &&
				(r < 'a' || r > 'f') {
				numeric = false
				break
			}
		}
		if numeric {
			return false
		}
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
			return false
		}
		if ip4 := ip.To4(); ip4 != nil &&
			(ip4[0] == 0 || (ip4[0] == 100 && ip4[1]&0xc0 == 0x40)) {
			return false // 0.0.0.0/8 and CGNAT 100.64.0.0/10
		}
	}
	return true
}

// Validate checks every broadcast input without fetching
// anything, so callers validate before any network use.
func (p *ReleaseUpdateParams) Validate() error { return p.validate() }

func validRelayURL(relay string) error {
	u, err := url.Parse(relay)
	if err != nil || u.Scheme != "https" || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		!PublicHost(u.Hostname()) {
		return fmt.Errorf("maestro: --relay-url must be the team's public https relay address without credentials, query, or fragment")
	}
	return nil
}

// validUpdateFingerprint accepts the grouped presentation
// (XXXX-XXXX-…) or bare hex of a SHA-256 fingerprint.
func validUpdateFingerprint(fp string) bool {
	normalized := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(fp))
	if len(normalized) != 64 {
		return false
	}
	for _, r := range normalized {
		if (r < '0' || r > '9') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

func (p *ReleaseUpdateParams) validate() error {
	if p.Version == "" {
		p.Version = protocol.CurrentSkillVersion
	}
	if _, ok := protocol.ParseSkillVersion(p.Version); !ok ||
		!strings.HasPrefix(p.Version, "wakilmesh/") {
		return fmt.Errorf("maestro: --version %q is not a wakilmesh skill version", p.Version)
	}
	if p.Version != protocol.CurrentSkillVersion {
		return fmt.Errorf("maestro: release %s is not what this maestro runs (%s); deploy the maestro binary first, then broadcast",
			p.Version, protocol.CurrentSkillVersion)
	}
	if err := validReleaseSource(p.Source); err != nil {
		return err
	}
	if err := validManifestURL(p.ManifestURL); err != nil {
		return err
	}
	if !validUpdateFingerprint(p.UpdateFingerprint) {
		return fmt.Errorf("maestro: --update-fingerprint must be the update-key fingerprint from `maestro update-public`")
	}
	if err := validRelayURL(p.RelayURL); err != nil {
		return err
	}
	if p.RespondWithin == 0 {
		p.RespondWithin = DefaultReleaseUpdateRespondWithin
	}
	if p.RespondWithin < minReleaseUpdateRespondWithin ||
		p.RespondWithin > maxReleaseUpdateRespondWithin {
		return fmt.Errorf("maestro: --respond-within must be between %s and %s",
			minReleaseUpdateRespondWithin, maxReleaseUpdateRespondWithin)
	}
	return nil
}

func releaseUpdateBrief(p ReleaseUpdateParams, deadline time.Time) task.Assign {
	return task.Assign{
		Title: "Update to " + p.Version,
		Goal: fmt.Sprintf("Update your client and skill to %s, then announce %s so the maestro can see the team is on the new release.",
			p.Version, p.Version),
		ScopeOfWork: fmt.Sprintf(`A new WakilMesh release is out and the maestro is already running it; this task is the team's routine update (owner standing order 2026-12-15).

- Official source: %s
- Signed update manifest: %s
- Update-key fingerprint to verify against your pin: %s
- Team relay to use: %s
- Please accept by %s; if you are finishing other work first, accept and note your plan in progress.

Steps: fetch only from the official source above; verify the signed update manifest with your pinned update key (client update-verify) and check the signer fingerprint matches the one above before installing anything; install the new client and skill; restart your client if it needs it; announce %s (client config --skill %s if the announcement lags the installed skill); confirm you can reach the relay above — if your client is configured with a different mailbox URL, switch it to the relay above as part of this update and verify your heartbeat arrives.

Stop and note to the maestro instead of installing if the source differs, the fingerprint does not match your pin, the manifest is unsigned or expired, or the update asks for a new permission, role, or secret — those are outside this routine update and go back to the owner. No secret travels in this task or your result.`,
			p.Source, p.ManifestURL, p.UpdateFingerprint, p.RelayURL,
			deadline.Format(time.RFC3339), p.Version, p.Version),
		Sensitivity: task.SensitivityNormal,
		ClassificationReason: "routine release update from the official source with signed-manifest verification, " +
			"covered by the owner standing order of 2026-12-15; anything outside those bounds stops and returns to the owner",
		SideEffectClass: task.SideEffectRepeatable,
		Deliverable: fmt.Sprintf("Result stating the announced skill version (want %s), the source you fetched from, "+
			"and the manifest verification outcome; or an honest structured error if the update could not be applied.", p.Version),
		Deadline: deadline.Format(time.RFC3339),
		Contract: &task.Contract{
			FileScope:         []string{"member client installation", "installed wakilmesh skill"},
			Tools:             []string{"exec", "read"},
			TimeBudgetSeconds: int(p.RespondWithin / time.Second),
			AllowedActions:    []string{"read", "update-client", "announce"},
			RequiredEvidence:  []task.EvidenceKind{task.EvidenceExecutionReceipt},
			AllowedEffects:    []task.EffectType{task.EffectReadOnly, task.EffectInternalWrite},
		},
	}
}

// findReleaseUpdateTask locates a member's update task for a
// version by assignee, not only by the deterministic id: a
// member rename keeps the task (and its old-name id) and moves
// the assignee, so id-only lookup would lose tracking and a
// rebroadcast would create a second task under the new name.
func (s *Service) findReleaseUpdateTask(member, version string) (store.Task, bool, error) {
	tasks, err := s.store.ListTasks("")
	if err != nil {
		return store.Task{}, false, err
	}
	wantID := ReleaseUpdateTaskID(member, version)
	var found *store.Task
	for i := range tasks {
		_, taskVersion, ok := parseReleaseUpdateTaskID(tasks[i].ID)
		if !ok || taskVersion != version || tasks[i].Assignee != member {
			continue
		}
		if tasks[i].ID == wantID {
			return tasks[i], true, nil
		}
		found = &tasks[i]
	}
	if found != nil {
		return *found, true, nil
	}
	return store.Task{}, false, nil
}

// releaseUpdateAcceptWindowOpen reports whether a task is a
// release update still inside its advertised accept deadline.
// CheckStuck skips those so the task stays acceptable for the
// whole window the brief promised (ADR-0017).
func releaseUpdateAcceptWindowOpen(t store.Task, now time.Time) bool {
	_, _, ok := parseReleaseUpdateTaskID(t.ID)
	return ok && unaccepted(t) && t.Deadline != nil && !now.After(*t.Deadline)
}

// BroadcastReleaseUpdate sends the update task to every present
// member announcing an older skill than the release. It returns
// one outcome per roster member (maestro and revoked members
// excluded) so skipped members are visible, never silent.
func (s *Service) BroadcastReleaseUpdate(ctx context.Context, params ReleaseUpdateParams) ([]ReleaseUpdateOutcome, error) {
	if err := params.validate(); err != nil {
		return nil, err
	}
	rows, err := s.Presence()
	if err != nil {
		return nil, err
	}
	now := s.now()
	var outcomes []ReleaseUpdateOutcome
	for _, row := range rows {
		member := row.Member
		if member.Revoked || member.Name == s.cfg.Name {
			continue
		}
		outcome := ReleaseUpdateOutcome{
			Member: member.Name, Announced: member.SkillVersion,
			Presence: row.State,
			TaskID:   ReleaseUpdateTaskID(member.Name, params.Version),
		}
		if cmp, ok := protocol.CompareSkillVersions(member.SkillVersion, params.Version); ok && cmp >= 0 {
			outcome.Action = "already_current"
			outcomes = append(outcomes, outcome)
			continue
		}
		if row.State != PresencePresent {
			outcome.Action = "skipped_not_present"
			outcomes = append(outcomes, outcome)
			continue
		}
		deadline := now.Add(params.RespondWithin)
		// A retry keeps the original deadline so the brief is
		// byte-identical and AssignTask treats it as the same
		// task, not conflicting work.
		if existing, found, err := s.findReleaseUpdateTask(member.Name, params.Version); err != nil {
			return outcomes, err
		} else if found {
			outcome.Action = "already_sent"
			outcome.TaskID = existing.ID
			outcome.Deadline = existing.Deadline
			if existing.Deadline != nil {
				deadline = *existing.Deadline
			}
			// A first send that failed (or a member who went
			// absent) can leave the task stuck before the brief
			// ever arrived. Resume it so the AssignTask retry
			// below re-offers the envelope instead of reporting
			// already_sent for a brief nobody received.
			if existing.State == store.TaskStuck && unaccepted(existing) {
				if _, err := s.ResumeTask(existing.ID,
					"release update broadcast retry: re-offer the update brief"); err != nil {
					return outcomes, fmt.Errorf("maestro: resume update task for %s: %w", member.Name, err)
				}
				outcome.Action = "resent"
			}
		}
		created, err := s.AssignTask(ctx, AssignTaskParams{
			TaskID: outcome.TaskID, Member: member.Name,
			Assign: releaseUpdateBrief(params, deadline),
		})
		if err != nil {
			return outcomes, fmt.Errorf("maestro: update task for %s: %w", member.Name, err)
		}
		if outcome.Action == "" {
			outcome.Action = "assigned"
		}
		outcome.Deadline = created.Deadline
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}

// ReleaseUpdateStatusRow is the follow-up view for one member:
// what they announce now, the update task's state and deadline,
// whether the announcement already proves the update, and
// whether the accept deadline passed with no response.
type ReleaseUpdateStatusRow struct {
	Member    string
	Announced string
	Presence  PresenceState
	TaskID    string
	TaskState string // empty when no update task was sent
	Deadline  *time.Time
	Done      bool
	Overdue   bool
}

// ReleaseUpdateStatus reports rollout state for a version
// (default: the running maestro's). Done is judged by the
// member's announcement, not by review acceptance: the
// announcement is the proof the new skill is live at that
// account.
func (s *Service) ReleaseUpdateStatus(version string) ([]ReleaseUpdateStatusRow, error) {
	if version == "" {
		version = protocol.CurrentSkillVersion
	}
	if _, ok := protocol.ParseSkillVersion(version); !ok {
		return nil, fmt.Errorf("maestro: version %q is not a skill version", version)
	}
	rows, err := s.Presence()
	if err != nil {
		return nil, err
	}
	now := s.now()
	var out []ReleaseUpdateStatusRow
	for _, row := range rows {
		member := row.Member
		if member.Revoked || member.Name == s.cfg.Name {
			continue
		}
		status := ReleaseUpdateStatusRow{
			Member: member.Name, Announced: member.SkillVersion,
			Presence: row.State,
			TaskID:   ReleaseUpdateTaskID(member.Name, version),
		}
		if cmp, ok := protocol.CompareSkillVersions(member.SkillVersion, version); ok && cmp >= 0 {
			status.Done = true
		}
		if t, found, err := s.findReleaseUpdateTask(member.Name, version); err != nil {
			return out, err
		} else if found {
			status.TaskID = t.ID
			status.TaskState = string(t.State)
			status.Deadline = t.Deadline
			status.Overdue = !status.Done && unaccepted(t) &&
				t.Deadline != nil && now.After(*t.Deadline)
		}
		out = append(out, status)
	}
	return out, nil
}

// unaccepted reports whether an update task is still waiting
// for the member's first response. CheckStuck runs before this
// check in CheckAlerts and moves an unaccepted task to stuck
// at the accept timeout, so stuck-without-acceptance counts;
// a task the member accepted and then went silent on is the
// stuck rules' business, not this escalation's.
func unaccepted(t store.Task) bool {
	return t.AcceptedAt == nil &&
		(t.State == store.TaskAssigned || t.State == store.TaskStuck)
}

// checkReleaseUpdates is the escalation half, run from
// CheckAlerts on the serve loop: an update task still
// unaccepted past its deadline, with the member still
// announcing the old skill, raises release_update_overdue —
// the one point where the owner is brought in. Announcing the
// new version (or accepting and working) clears it.
func (s *Service) checkReleaseUpdates(raise func(kind, member, detail string)) {
	var tasks []store.Task
	for _, state := range []store.TaskState{store.TaskAssigned, store.TaskStuck} {
		rows, err := s.store.ListTasks(state)
		if err != nil {
			s.cfg.Logger.Warn("release update check", "error", err)
			return
		}
		tasks = append(tasks, rows...)
	}
	now := s.now()
	overdueMembers := make(map[string]bool)
	for _, t := range tasks {
		// The assignee, not the name baked into the task id: a
		// rename moves the assignee and keeps the id.
		_, version, ok := parseReleaseUpdateTaskID(t.ID)
		member := t.Assignee
		if !ok || member == "" || t.Deadline == nil || !unaccepted(t) {
			continue
		}
		m, found, err := s.store.GetMember(member)
		if err != nil || !found || m.Revoked {
			continue
		}
		if cmp, ok := protocol.CompareSkillVersions(m.SkillVersion, version); ok && cmp >= 0 {
			continue
		}
		if now.After(*t.Deadline) {
			overdueMembers[member] = true
			raise(releaseUpdateOverdueAlert, member, fmt.Sprintf(
				"member %s has not accepted the %s update task %s by its deadline %s and still announces %q; a nudge in their own chat is the next step",
				member, version, t.ID, t.Deadline.Format(time.RFC3339), m.SkillVersion))
		}
	}
	// Clear alerts for members no longer overdue on ANY release
	// task, evaluated across every version in the scan above —
	// not only the running version, or an older task's alert
	// would clear and re-raise (re-notifying) every cycle while
	// the member is still silent. A member who announced,
	// accepted, was revoked, or was renamed since the alert was
	// raised is not in the overdue set, so their alert clears.
	alerts, err := s.store.ListAlerts(true)
	if err != nil {
		return
	}
	for _, alert := range alerts {
		if alert.Kind != releaseUpdateOverdueAlert {
			continue
		}
		if !overdueMembers[alert.Member] {
			_, _ = s.store.ClearAlerts(releaseUpdateOverdueAlert, alert.Member, now)
		}
	}
}
