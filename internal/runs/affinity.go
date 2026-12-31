package runs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/curedbylethe/koryphos/internal/profile"
)

const (
	SessionMaxContinuations = 2
	SessionIdleTTL          = 30 * time.Minute
)

type SessionInvalidation string

const (
	SessionWorktreeChanged    SessionInvalidation = "worktree_changed"
	SessionBranchChanged      SessionInvalidation = "branch_changed"
	SessionRevisionChanged    SessionInvalidation = "revision_changed"
	SessionSettingsChanged    SessionInvalidation = "settings_changed"
	SessionRoleMismatch       SessionInvalidation = "role_mismatch"
	SessionReviewIsolation    SessionInvalidation = "review_isolation"
	SessionMissing            SessionInvalidation = "session_missing"
	SessionHarnessUnsupported SessionInvalidation = "harness_unsupported"
	SessionReuseLimitExceeded SessionInvalidation = "reuse_limit_exceeded"
	SessionExpired            SessionInvalidation = "session_expired"
	SessionContextExhausted   SessionInvalidation = "context_exhausted"
)

func (reason SessionInvalidation) Error() string { return string(reason) }

const (
	SessionFresh         = "fresh"
	SessionResumed       = "resumed"
	SessionFallbackFresh = "fallback_fresh"
)

type SessionBinding struct {
	Repo           string           `json:"repo"`
	Tree           string           `json:"tree"`
	Identity       worktreeIdentity `json:"tree_identity"`
	Branch         string           `json:"branch"`
	Head           string           `json:"expected_head"`
	Harness        string           `json:"harness"`
	Account        string           `json:"account,omitempty"`
	AccountBinding string           `json:"account_binding,omitempty"`
	Model          string           `json:"model,omitempty"`
	Effort         string           `json:"effort,omitempty"`
	MinimumEffort  string           `json:"minimum_effort,omitempty"`
	MaximumEffort  string           `json:"maximum_effort,omitempty"`
	Speed          string           `json:"speed,omitempty"`
	Sandbox        string           `json:"sandbox,omitempty"`
	NativeProfile  string           `json:"native_profile,omitempty"`
	Mode           string           `json:"mode,omitempty"`
	Skill          string           `json:"skill,omitempty"`
	Workflow       string           `json:"workflow,omitempty"`
	Role           string           `json:"role"`
}

type SessionAffinity struct {
	Predecessor       string              `json:"predecessor,omitempty"`
	Mode              string              `json:"mode"`
	SessionID         string              `json:"session_id,omitempty"`
	LineageRoot       string              `json:"lineage_root,omitempty"`
	ReuseCount        int                 `json:"reuse_count"`
	ExpiresAt         time.Time           `json:"expires_at,omitzero"`
	Reason            string              `json:"reason,omitempty"`
	InvalidatedReason SessionInvalidation `json:"invalidated_reason,omitempty"`
	FallbackFresh     bool                `json:"fallback_fresh,omitempty"`
	ContextExhausted  bool                `json:"context_exhausted,omitempty"`
	Binding           SessionBinding      `json:"binding"`
	BriefDigests      map[int]string      `json:"instruction_digests,omitempty"`
	Resolution        *SessionResolution  `json:"resolution,omitempty"`
}

// SessionResolution preserves the explicit selection, overrides, and route plan
// fingerprint used to resolve a resumed or fallback worker.
type SessionResolution struct {
	ExplicitProfile    bool             `json:"explicit_profile,omitempty"`
	Profile            string           `json:"profile,omitempty"`
	Category           string           `json:"category,omitempty"`
	Phase              string           `json:"phase,omitempty"`
	RequireRoutedTrust bool             `json:"require_routed_trust,omitempty"`
	Invocation         profile.Settings `json:"invocation,omitzero"`
	Worker             profile.Settings `json:"worker,omitzero"`
	PlanFingerprint    string           `json:"plan_fingerprint,omitempty"`
}

// SessionAdmission carries launch intent. Reserve computes the binding from the
// selected configuration and the checkout it verifies under the state lock.
type SessionAdmission struct {
	Predecessor       string
	FallbackFresh     bool
	AccountBinding    string
	InstructionDigest string
	FallbackFrom      string
	LockReason        string
	Resolution        *SessionResolution
}

// NormalizeTaskRef makes a local task reference explicit before comparison.
func NormalizeTaskRef(run, ref string) (string, error) {
	if ref == "" {
		return "", nil
	}
	if source, task, qualified := strings.Cut(ref, "/"); qualified {
		run, ref = source, task
	}
	if checkName(run) != nil || checkName(ref) != nil {
		return "", errors.New("expected a task reference in [RUN/]TASK form")
	}
	return run + "/" + ref, nil
}

func (task *Task) IsReview() bool {
	if task.Reviews != "" || (task.Route != nil && task.Route.Category == "review") {
		return true
	}
	var settings profile.Settings
	return json.Unmarshal(task.Config, &settings) == nil && settings.Category == "review"
}

func sessionBinding(repo string, task *Task, account string) SessionBinding {
	var s profile.Settings
	_ = json.Unmarshal(task.Config, &s)
	role := "worker"
	if task.IsReview() {
		role = "review"
	}
	binding := SessionBinding{
		Repo: repo, Tree: task.Tree, Identity: task.TreeIdentity, Branch: task.Branch, Head: task.Start,
		Role: role,
	}
	return binding.withSettings(s, account)
}

func (b SessionBinding) withSettings(s profile.Settings, account string) SessionBinding {
	b.Harness, b.Account, b.AccountBinding = s.Harness, s.Account, account
	b.Model, b.Effort, b.Speed = s.Model, s.Effort, s.Speed
	b.MinimumEffort, b.MaximumEffort = s.MinimumEffort, s.MaximumEffort
	b.Sandbox, b.NativeProfile, b.Mode = s.Sandbox, s.NativeProfile, s.Mode
	b.Skill, b.Workflow = s.Skill, s.Workflow
	return b
}

func (b SessionBinding) MatchesSettings(s profile.Settings, account string) bool {
	return b == b.withSettings(s, account)
}

// ProbeCheckpointRevision verifies a report or retirement with bounded Git
// probes. Run it before taking a ledger lock.
func ProbeCheckpointRevision(runID string, task *Task) string {
	run, err := Load(runID)
	if err != nil {
		return ""
	}
	actual, err := readSessionCheckout(task.Tree)
	if err != nil || actual.root != task.Tree || actual.common != run.Repo || actual.branch != task.Branch {
		return ""
	}
	identity, err := identifyWorktree(actual.root)
	if err != nil || (task.TreeIdentity != (worktreeIdentity{}) && identity != task.TreeIdentity) {
		return ""
	}
	return actual.head
}

func readSessionCheckout(tree string) (checkout, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandGitTimeout)
	defer cancel()
	return readCheckoutWithGit(tree, func(dir string, args ...string) (string, error) {
		return commandGit(ctx, dir, args...)
	})
}

func (task *Task) Checkpoint(head string) {
	task.CheckpointRevision = head
	task.CheckpointUnverified = head == ""
}

func (task *Task) sessionRevision() string {
	if task.CheckpointRevision != "" {
		return task.CheckpointRevision
	}
	if task.CheckpointUnverified {
		return ""
	}
	if task.Reviewed != "" {
		return task.Reviewed
	}
	return task.Start
}

func (task *Task) SaveSessionInstructionDigest(digest string) {
	if task.Session == nil || digest == "" {
		return
	}
	session := *task.Session
	session.BriefDigests = maps.Clone(session.BriefDigests)
	if session.BriefDigests == nil {
		session.BriefDigests = make(map[int]string)
	}
	session.BriefDigests[task.Attempt] = digest
	task.Session = &session
}

func (task *Task) InvalidateSession(reason SessionInvalidation) {
	session := *task.Session
	session.InvalidatedReason = reason
	task.Session = &session
}

func (task *Task) nativeSessions(match func(string) bool) bool {
	if task.Session != nil && task.Session.SessionID != "" && match(task.Session.SessionID) {
		return true
	}
	for _, attempt := range task.Attempts {
		if attempt.Response != nil && attempt.Response.Session != "" && match(attempt.Response.Session) {
			return true
		}
		for _, turn := range attempt.PriorTurns {
			if turn.Session != "" && match(turn.Session) {
				return true
			}
		}
	}
	return false
}

// CodexSessionHolders finds tasks that recorded this native session in any run.
func (r *Run) CodexSessionHolders(excludeTaskID, sessionID string) ([]*Task, error) {
	var holders []*Task
	err := r.eachRun(func(otherRun *Run) {
		for _, other := range otherRun.Tasks {
			if !(otherRun.ID == r.ID && other.ID == excludeTaskID) &&
				other.ConfiguredHarness() == "codex" &&
				other.nativeSessions(func(s string) bool { return s == sessionID }) {
				holders = append(holders, other)
			}
		}
	})
	return holders, err
}

func (r *Run) competingSession(task *Task, id string) (bool, error) {
	conflict := false
	err := r.eachRun(func(run *Run) {
		for _, other := range run.Tasks {
			if !(run.ID == r.ID && other.ID == task.ID) && other.holdsWorktree() &&
				other.nativeSessions(func(session string) bool { return session == id }) {
				conflict = true
			}
		}
	})
	return conflict, err
}

func (r *Run) sessionHistory() (map[string]taskLocation, error) {
	history := make(map[string]taskLocation)
	err := r.eachRun(func(run *Run) {
		for _, task := range run.Tasks {
			loc := taskLocation{run, task}
			history[loc.ref()] = loc
		}
	})
	return history, err
}

func (r *Run) planSession(task *Task, request SessionAdmission, now time.Time) (*SessionAffinity, *Task, error) {
	ref, err := NormalizeTaskRef(r.ID, request.Predecessor)
	if err != nil {
		return nil, nil, err
	}
	plan := &SessionAffinity{
		Mode: SessionFresh, Reason: "fresh", Predecessor: ref, LineageRoot: r.ID + "/" + task.ID,
		FallbackFresh: request.FallbackFresh, Binding: sessionBinding(r.Repo, task, request.AccountBinding),
	}
	if ref == "" {
		return plan, nil, nil
	}
	if task.IsReview() {
		// All review resumes are prohibited, including aliases into the objective family.
		return nil, nil, SessionReviewIsolation
	}
	history, err := r.sessionHistory()
	if err != nil {
		return nil, nil, err
	}
	loc := history[ref]
	if loc.task != nil && !samePath(r.Repo, loc.run.Repo) {
		loc = taskLocation{}
	}
	if loc.task != nil && loc.task.IsReview() {
		return nil, nil, SessionReviewIsolation
	}
	reason, err := r.resumeEligibility(task, plan, loc, history, now)
	if err != nil {
		return nil, nil, err
	}
	fallbackReason := "resume_ineligible"
	if reason == "" && request.LockReason != "" {
		reason, fallbackReason = SessionMissing, request.LockReason
	}
	if reason != "" && (!request.FallbackFresh || reason == SessionReviewIsolation) {
		return nil, nil, reason
	}
	if loc.task != nil && loc.task.Command == nil && request.InstructionDigest != "" {
		if err := distinctSessionBrief(history, ref, request.InstructionDigest, ""); err != nil {
			return nil, nil, err
		}
	}
	if loc.task != nil && loc.task.Command == nil {
		plan.LineageRoot = sessionRoot(loc)
	}
	plan.Resolution = request.Resolution
	if reason != "" {
		plan.Mode, plan.Reason, plan.InvalidatedReason = SessionFallbackFresh, fallbackReason, reason
		return plan, loc.task, nil
	}
	plan.Mode, plan.Reason = SessionResumed, "eligible"
	plan.SessionID = loc.task.Attempts[loc.task.Attempt].Response.Session
	plan.ReuseCount = r.sessionReuseCount(history, plan.LineageRoot, plan.SessionID) + 1
	plan.ExpiresAt = sessionActivity(loc.task).Add(SessionIdleTTL)
	return plan, loc.task, nil
}

func sessionRoot(loc taskLocation) string {
	if loc.task.Session != nil && loc.task.Session.LineageRoot != "" {
		return loc.task.Session.LineageRoot
	}
	return loc.ref()
}

func (r *Run) sessionReuseCount(history map[string]taskLocation, root, id string) int {
	count := 0
	for _, loc := range history {
		s := loc.task.Session
		if s != nil && s.Mode == SessionResumed && (s.LineageRoot == root || s.SessionID == id) && samePath(r.Repo, loc.run.Repo) {
			count++
		}
	}
	return count
}

func sessionActivity(task *Task) time.Time {
	entry := task.Attempts[task.Attempt]
	latest := entry.Evidence.Timing.ReportedAt
	if at := entry.Evidence.Timing.ResponseAt; at.After(latest) {
		latest = at
	}
	if entry.Response != nil && entry.Response.ReceivedAt.After(latest) {
		latest = entry.Response.ReceivedAt
	}
	if !latest.IsZero() {
		return latest
	}
	return task.UpdatedAt
}

func (r *Run) resumeEligibility(task *Task, plan *SessionAffinity, loc taskLocation, history map[string]taskLocation, now time.Time) (SessionInvalidation, error) {
	prior := loc.task
	if !profile.SupportsSessionResume(plan.Binding.Harness) {
		return SessionHarnessUnsupported, nil
	}
	if prior == nil || prior.Command != nil || prior.holdsWorktree() ||
		(prior.State != "reported" && prior.State != "retired") {
		return SessionMissing, nil
	}
	previous := sessionBinding(loc.run.Repo, prior, "")
	if prior.Route != nil {
		previous.AccountBinding = prior.Route.AccountBinding
	}
	if prior.Session != nil {
		previous = prior.Session.Binding
	}
	if !profile.SupportsSessionResume(previous.Harness) {
		return SessionHarnessUnsupported, nil
	}
	previous.Head = prior.sessionRevision()
	if prior.CheckpointUnverified && previous.Head == "" {
		return SessionRevisionChanged, nil
	}
	if reason := compareSessionCheckout(plan.Binding, previous); reason != "" {
		return reason, nil
	}
	if plan.Binding.Role != previous.Role {
		return SessionRoleMismatch, nil
	}
	if plan.Binding != previous || (previous.Harness == "codex" && previous.AccountBinding == "") ||
		plan.Binding.Mode == "exec" {
		return SessionSettingsChanged, nil
	}
	if prior.Session != nil && prior.Session.ContextExhausted {
		return SessionContextExhausted, nil
	}
	response := prior.Attempts[prior.Attempt].Response
	if response == nil || !profile.ValidSessionID(response.Session) ||
		(prior.Session != nil && prior.Session.Mode == SessionResumed && response.Session != prior.Session.SessionID) {
		return SessionMissing, nil
	}
	if r.sessionReuseCount(history, sessionRoot(loc), response.Session) >= SessionMaxContinuations {
		return SessionReuseLimitExceeded, nil
	}
	if now.After(sessionActivity(prior).Add(SessionIdleTTL)) {
		return SessionExpired, nil
	}
	conflict, err := r.competingSession(task, response.Session)
	if conflict {
		return SessionMissing, err
	}
	return "", err
}

func compareSessionCheckout(current, previous SessionBinding) SessionInvalidation {
	switch {
	case current.Repo != previous.Repo, current.Tree != previous.Tree,
		current.Identity != previous.Identity, current.Identity == (worktreeIdentity{}):
		return SessionWorktreeChanged
	case current.Branch != previous.Branch:
		return SessionBranchChanged
	case current.Head == "", current.Head != previous.Head:
		return SessionRevisionChanged
	}
	return ""
}

// CheckSessionDispatch must run under the state lock, before recording send intent.
func (r *Run) CheckSessionDispatch(task *Task, now time.Time) (SessionInvalidation, error) {
	session := task.Session
	if session == nil || session.Mode != SessionResumed || task.Attempt != 1 {
		return "", nil
	}
	if session.InvalidatedReason != "" {
		return session.InvalidatedReason, nil
	}
	if task.IsReview() {
		return SessionReviewIsolation, nil
	}
	if session.ContextExhausted {
		return SessionContextExhausted, nil
	}
	if !profile.ValidSessionID(session.SessionID) {
		return SessionMissing, nil
	}
	if now.After(session.ExpiresAt) {
		return SessionExpired, nil
	}
	actual, err := readSessionCheckout(task.Tree)
	if actual.root != session.Binding.Tree || actual.common != session.Binding.Repo {
		return SessionWorktreeChanged, nil
	}
	identity, statErr := identifyWorktree(actual.root)
	if statErr != nil || identity != session.Binding.Identity {
		return SessionWorktreeChanged, nil
	}
	if actual.branch != session.Binding.Branch {
		return SessionBranchChanged, nil
	}
	if err != nil || actual.head != session.Binding.Head {
		return SessionRevisionChanged, nil
	}
	conflict, err := r.competingSession(task, session.SessionID)
	if conflict {
		return SessionMissing, err
	}
	return "", err
}

// PreviewSession runs the same affinity checks on a read-only ledger snapshot.
func (r *Run) PreviewSession(request Reservation) (*SessionAffinity, error) {
	actual, err := newEvidence(r).checkout(request.Tree)
	if err != nil {
		return nil, err
	}
	identity, err := identifyWorktree(actual.root)
	if err != nil {
		return nil, err
	}
	if request.Session == nil {
		return nil, errors.New("session preview requires an admission")
	}
	task := &Task{ID: request.ID, Tree: actual.root, TreeIdentity: identity, Branch: actual.branch,
		Start: actual.head, Config: request.Config, Reviews: request.Reviews}
	plan, _, err := r.planSession(task, *request.Session, time.Now().UTC())
	return plan, err
}

func distinctSessionBrief(history map[string]taskLocation, ref, digest, exclude string) error {
	anchor := history[ref]
	if anchor.task == nil {
		return errors.New("cannot verify session brief lineage")
	}
	links := make(map[string][]string)
	connect := func(left, right string) {
		if left != right && right != "" {
			links[left] = append(links[left], right)
			links[right] = append(links[right], left)
		}
	}
	for ref, loc := range history {
		task := loc.task
		if task.Command != nil {
			continue
		}
		if task.Session != nil {
			for _, related := range []string{task.Session.LineageRoot, task.Session.Predecessor} {
				if related, err := NormalizeTaskRef(loc.run.ID, related); err == nil {
					connect(ref, related)
				}
			}
		}
		task.nativeSessions(func(id string) bool {
			connect(ref, "session:"+id)
			return false
		})
	}
	seen := make(map[string]bool)
	queue := []string{ref}
	for len(queue) != 0 {
		ref := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if !seen[ref] {
			seen[ref] = true
			queue = append(queue, links[ref]...)
		}
	}
	for _, ref := range slices.Sorted(maps.Keys(seen)) {
		task := history[ref].task
		if ref == exclude || task == nil || task.Command != nil {
			continue
		}
		for attempt := 1; attempt <= task.Attempt; attempt++ {
			previous := task.InstructionDigestForAttempt(attempt)
			if task.Session != nil && task.Session.BriefDigests[attempt] != "" {
				previous = task.Session.BriefDigests[attempt]
			}
			if previous == "" {
				path := task.Attempts[attempt].Brief
				if attempt == task.Attempt {
					path = task.Brief
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return fmt.Errorf("cannot verify prior brief for %s attempt %d", ref, attempt)
				}
				brief := string(data)
				var s profile.Settings
				_ = json.Unmarshal(task.Config, &s)
				if s.Skill != "" {
					brief = strings.TrimPrefix(brief, "Use the "+s.Skill+" skill.\n")
				}
				if s.Workflow != "" {
					brief = strings.TrimPrefix(brief, "Follow the "+s.Workflow+" workflow.\n")
				}
				previous = InstructionDigest(brief)
			}
			if previous == digest {
				return fmt.Errorf("brief is identical to the brief of %s attempt %d in the session lineage", ref, attempt)
			}
		}
	}
	return nil
}

func (r *Run) CheckSessionBrief(task *Task, digest string) error {
	session := task.Session
	if (session == nil || (session.Predecessor == "" && session.LineageRoot == "")) &&
		!task.nativeSessions(func(string) bool { return true }) {
		return nil
	}
	history, err := r.sessionHistory()
	if err != nil {
		return err
	}
	ref := r.ID + "/" + task.ID
	return distinctSessionBrief(history, ref, digest, ref)
}

func reservationIsReview(request Reservation) bool {
	task := Task{Config: request.Config, Reviews: request.Reviews}
	if request.Route != nil {
		task.Route = &request.Route.Record
	}
	return task.IsReview()
}

func sameSessionConfig(left, right json.RawMessage) bool {
	var a, b bytes.Buffer
	return json.Compact(&a, left) == nil && json.Compact(&b, right) == nil && bytes.Equal(a.Bytes(), b.Bytes())
}

func (r *Run) sessionFallbackSource(request Reservation) (*Task, error) {
	admission := request.Session
	source := r.Tasks[admission.FallbackFrom]
	if source == nil || source.Session == nil || source.Session.Mode != SessionResumed ||
		!source.Session.FallbackFresh || source.Session.InvalidatedReason == "" ||
		source.Session.InvalidatedReason == SessionReviewIsolation || source.IsReview() ||
		source.Attempt != 1 || !sameSessionConfig(source.Config, request.Config) ||
		source.Session.BriefDigests[1] != admission.InstructionDigest {
		return nil, errors.New("session fallback is not authorized by the failed launch")
	}
	if admission.AccountBinding != source.Session.Binding.AccountBinding {
		return nil, SessionSettingsChanged
	}
	entry := source.Attempts[1]
	var terminal struct{ Dispatch string }
	_ = json.Unmarshal(source.Terminal, &terminal)
	if !entry.Evidence.Timing.DispatchAt.IsZero() || entry.Response != nil ||
		(terminal.Dispatch != "pending" && terminal.Dispatch != "stopped" &&
			!(len(source.Terminal) == 0 && (source.State == "failed" || source.State == "uncertain"))) {
		return nil, errors.New("session fallback requires verified absence of delivery")
	}
	history, err := r.sessionHistory()
	if err != nil {
		return nil, err
	}
	ref := r.ID + "/" + source.ID
	if err := distinctSessionBrief(history, ref, admission.InstructionDigest, ref); err != nil {
		return nil, err
	}
	for _, existing := range r.Tasks {
		if existing.Replaces == r.ID+"/"+source.ID && existing.Session != nil &&
			existing.Session.Mode == SessionFallbackFresh {
			return nil, errors.New("session fallback already reserved")
		}
	}
	return source, nil
}

func (source *Task) freshFallback(r *Run, task *Task, admission SessionAdmission) *SessionAffinity {
	return &SessionAffinity{
		Mode: SessionFallbackFresh, Predecessor: r.ID + "/" + source.ID, Reason: "resume_failed",
		LineageRoot: r.ID + "/" + task.ID, InvalidatedReason: source.Session.InvalidatedReason,
		Binding: sessionBinding(r.Repo, task, admission.AccountBinding), Resolution: source.Session.Resolution,
	}
}

// CheckReviewSession enforces the review boundary across objective links in both
// directions. Read historical responses as well as native IDs claimed at launch.
func (r *Run) CheckReviewSession(task *Task, id string) error {
	history, err := r.reviewHistory()
	if err != nil {
		return err
	}
	links := make(map[string][]string)
	connect := func(left, right string) {
		if right != "" {
			links[left] = append(links[left], right)
			links[right] = append(links[right], left)
		}
	}
	for ref, loc := range history {
		// Give objectives their own node namespace.
		if loc.task.Objective != "" {
			connect(ref, "objective:"+loc.task.Objective)
		}
		if loc.task.Reviews != "" {
			connect(ref, loc.run.ID+"/"+loc.task.Reviews)
		}
		if replacement, err := NormalizeTaskRef(loc.run.ID, loc.task.Replaces); err == nil {
			connect(ref, replacement)
		}
		if loc.task.Session != nil {
			if prior, err := NormalizeTaskRef(loc.run.ID, loc.task.Session.Predecessor); err == nil {
				connect(ref, prior)
			}
		}
	}
	queue := []string{r.ID + "/" + task.ID}
	review := task.IsReview()
	seen := make(map[string]bool)
	for len(queue) > 0 {
		ref := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if seen[ref] {
			continue
		}
		seen[ref] = true
		if loc := history[ref]; loc.task != nil && loc.task.IsReview() != review &&
			loc.task.nativeSessions(func(session string) bool { return session == id }) {
			return SessionReviewIsolation
		}
		queue = append(queue, links[ref]...)
	}
	return nil
}

// Hook processes inherit cmux's environment. Resolve sibling ledgers relative
// to the explicit receiver state home, even when XDG_STATE_HOME differs.
func (r *Run) reviewHistory() (map[string]taskLocation, error) {
	history := make(map[string]taskLocation)
	collect := func(run *Run) {
		for _, task := range run.Tasks {
			loc := taskLocation{run, task}
			history[loc.ref()] = loc
		}
	}
	if ambient, err := Dir(r.ID); err == nil && ambient == r.dir {
		return history, r.eachRun(collect)
	}
	app := filepath.Dir(r.dir)
	entries, err := os.ReadDir(app)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		run := r
		if entry.Name() != r.ID {
			dir := filepath.Join(app, entry.Name())
			if _, err := os.Lstat(filepath.Join(dir, ledgerName)); errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err := checkRunDir(dir); err != nil {
				return nil, ledgerLoadError{id: entry.Name(), err: err}
			}
			run, err = readRun(dir, entry.Name())
			if err != nil {
				return nil, err
			}
		}
		collect(run)
	}
	return history, nil
}

// UpdateSessionResponse makes receipt acceptance atomic with cross-run
// admission. The receiver's state home is part of its launch binding.
func UpdateSessionResponse(stateHome, id string, change func(*Run) error) error {
	dir, err := runDir(stateHome, id)
	if err != nil {
		return err
	}
	if err := checkRunDir(dir); err != nil {
		return ledgerLoadError{id: id, err: err}
	}
	lock, err := lockFile(filepath.Join(filepath.Dir(dir), ".reserve.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	return UpdateResponse(stateHome, id, change)
}

func (task *Task) MarkSessionContextExhausted() {
	if !task.Session.ContextExhausted {
		session := *task.Session
		session.ContextExhausted = true
		task.Session = &session
	}
}

// SessionTerminalClaimed detects a transport identity already bound to another
// task. Reported workers can still have an open terminal.
func (r *Run) SessionTerminalClaimed(taskID, terminalID string) (bool, error) {
	if terminalID == "" {
		return false, nil
	}
	claimed := false
	err := r.eachRun(func(run *Run) {
		for _, task := range run.Tasks {
			if run.ID == r.ID && task.ID == taskID {
				continue
			}
			var terminal struct{ ID string }
			if json.Unmarshal(task.Terminal, &terminal) == nil && terminal.ID == terminalID {
				claimed = true
			}
		}
	})
	return claimed, err
}

// PrivateSessionIDs includes native session IDs recorded in other runs.
func PrivateSessionIDs(runID string) (map[string]bool, error) {
	run, err := Load(runID)
	if err != nil {
		return nil, err
	}
	return privateSessionIDs(filepath.Dir(run.dir), run)
}

// AllPrivateSessionIDs includes native session IDs from every saved run.
func AllPrivateSessionIDs() (map[string]bool, error) {
	home, err := stateHome()
	if err != nil {
		return nil, err
	}
	app, err := stateAppDir(home)
	if err != nil {
		return nil, err
	}
	return privateSessionIDs(app, nil)
}

func privateSessionIDs(app string, current *Run) (map[string]bool, error) {
	var private map[string]bool
	collect := func(run *Run) {
		for _, task := range run.Tasks {
			task.nativeSessions(func(id string) bool {
				if private == nil {
					private = make(map[string]bool)
				}
				private[id] = true
				return false
			})
		}
	}
	if current != nil {
		collect(current)
	}
	err := scanRuns(app, current, func(run *Run) {
		if run != current {
			collect(run)
		}
	}, true)
	return private, err
}
