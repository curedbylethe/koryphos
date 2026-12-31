// Package runs stores local task reservations and Git review evidence.
package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// Run is a snapshot of a run ledger. Mutate persistent runs inside Update.
type Run struct {
	ID          string           `json:"id"`
	Repo        string           `json:"repo"`
	Limit       int              `json:"limit"`
	Tasks       map[string]*Task `json:"tasks"`
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
	EventFeed   *EventFeed       `json:"event_feed,omitempty"`
	Attribution *RunAttribution  `json:"attribution,omitempty"`

	RouteDecisions []RouteDecision `json:"route_decisions,omitempty"`

	dir string
}

// Task records a worktree reservation, its dispatch state and review evidence.
type Task struct {
	CandidateID      string          `json:"candidate_id,omitempty"`
	ReportedRevision string          `json:"reported_revision,omitempty"`
	Cause            string          `json:"cause,omitempty"`
	Because          string          `json:"because,omitempty"`
	NonReview        bool            `json:"non_review,omitempty"`
	ID               string          `json:"id"`
	Objective        string          `json:"objective"`
	Reviews          string          `json:"reviews,omitempty"`
	ExtraRounds      []ExtraRound    `json:"extra_rounds,omitempty"`
	Tree             string          `json:"tree"`
	Branch           string          `json:"branch"`
	Start            string          `json:"start"`
	Brief            string          `json:"brief"`
	State            string          `json:"state"`
	Blocker          string          `json:"blocker"`
	Report           string          `json:"report"`
	Reviewed         string          `json:"reviewed"`
	Deps             []string        `json:"deps"`
	Attempt          int             `json:"attempt"`
	Config           json.RawMessage `json:"config,omitempty"`
	Access           string          `json:"access,omitempty"`
	Replaces         string          `json:"replaces,omitempty"`
	Handoff          *Handoff        `json:"handoff,omitempty"`
	Terminal         json.RawMessage `json:"terminal,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
	StaleFrom        string          `json:"stale_from,omitempty"`
	StaleReason      string          `json:"stale_reason,omitempty"`

	TreeIdentity worktreeIdentity `json:"tree_identity,omitzero"`

	Session              *SessionAffinity `json:"session,omitempty"`
	CheckpointRevision   string           `json:"checkpoint_revision,omitempty"`
	CheckpointUnverified bool             `json:"checkpoint_unverified,omitempty"`

	Route *RouteRecord `json:"route,omitempty"`

	Command  *CommandEvidence      `json:"command,omitempty"`
	Attempts map[int]AttemptRecord `json:"attempts,omitempty"`
}

// ConfiguredHarness returns the harness from the saved worker configuration.
func (t *Task) ConfiguredHarness() string {
	var config struct{ Harness string }
	if json.Unmarshal(t.Config, &config) == nil {
		return config.Harness
	}
	return ""
}

// Reservation describes one worker start. A zero limit uses the run's limit.
type Reservation struct {
	ID, Tree, Brief string
	Deps            []string
	Config          json.RawMessage
	Producer        AttemptProducer
	Limit           int
	Replaces        string
	Reviews         string
	OverBudget      string
	Route           *RouteAdmission
	Session         *SessionAdmission
	Attribution     AttemptAttribution
	NonReview       bool
}

// Reserve claims a worktree and publishes the task under the state lock.
func Reserve(runID string, request Reservation) (*Run, error) {
	var reconciliation *gitReconciliation
	if request.Reviews != "" {
		run, err := Load(runID)
		if err != nil {
			return nil, err
		}
		reconciliation = probeReconciliation(run)
	}
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	return UpdateWithStateLock(runID, func(r *Run) error {
		claimRoute := func() error {
			var err error
			release, err = r.checkRouteAdmission(request)
			return err
		}
		if request.Session != nil && request.Session.FallbackFrom != "" {
			return r.reserve(request, reconciliation, nil)
		}
		if request.Session != nil && request.Session.Predecessor != "" {
			return r.reserve(request, reconciliation, claimRoute)
		}
		if err := claimRoute(); err != nil {
			return err
		}
		return r.reserve(request, reconciliation, nil)
	})
}

func (r *Run) reserve(request Reservation, reconciliation *gitReconciliation, claimRoute func() error) error {
	id, tree, brief, deps, config, limit := request.ID, request.Tree, request.Brief, request.Deps, request.Config, request.Limit
	if err := checkName(id); err != nil {
		return err
	}
	if _, exists := r.Tasks[id]; exists {
		return fmt.Errorf("task %q already exists", id)
	}
	if len(config) > 0 && !json.Valid(config) {
		return fmt.Errorf("invalid JSON configuration for task %q", id)
	}
	replaces, inheritedObjective, handoff, err := r.readHandoff(request.Replaces, request.Reviews)
	if err != nil {
		return err
	}
	if replaces != "" && request.Session != nil && request.Session.Predecessor != "" {
		predecessor, err := NormalizeTaskRef(r.ID, request.Session.Predecessor)
		if err != nil || predecessor != replaces {
			return errors.New("-replaces and -resume-from must refer to the same task")
		}
	}
	if request.Session != nil && (request.Session.Predecessor != "" || request.Session.FallbackFrom != "") && reservationIsReview(request) {
		return SessionReviewIsolation
	}
	var fallbackSource *Task
	if request.Session != nil && request.Session.FallbackFrom != "" {
		fallbackSource, err = r.sessionFallbackSource(request)
		if err != nil {
			return err
		}
		replaces, inheritedObjective = r.ID+"/"+fallbackSource.ID, fallbackSource.Objective
		if fallbackSource.Route != nil {
			route := *fallbackSource.Route
			route.SelectionSource = "session_fallback"
			request.Replaces = replaces
			request.Route = &RouteAdmission{Record: route, Previous: fallbackSource}
			release, err := r.checkRouteAdmission(request)
			if err != nil {
				return err
			}
			defer release()
		}
	}
	objective, err := r.taskObjective(id, request.Reviews, replaces, inheritedObjective)
	if err != nil {
		return err
	}
	task := &Task{ID: id, Objective: objective, Reviews: request.Reviews, Attempt: 1,
		Cause: request.Attribution.Cause, Because: request.Attribution.Because, NonReview: request.NonReview}
	if task.NonReview && task.Reviews != "" {
		return errors.New("-non-review cannot be combined with -reviews")
	}
	scope, target, err := r.reviewTarget(task, request.Attribution, AttemptEvidence{})
	if err != nil {
		return err
	}
	if err := r.reserveReviewRound(task, request.OverBudget, scope, target); err != nil {
		return err
	}
	if reconciliation != nil {
		// A refused review must leave the ledger as it was.
		if err := reconciliation.apply(r); err != nil {
			return err
		}
	}
	inFlight := 0
	for _, task := range r.Tasks {
		if task.holdsSlot() {
			inFlight++
		}
	}
	if limit == 0 {
		limit = r.Limit
	}
	limit = min(limit, r.Limit)

	evidence := newEvidence(r)
	seen := make(map[string]bool, len(deps))
	for _, dep := range deps {
		if err := checkName(dep); err != nil {
			return err
		}
		if dep == id || seen[dep] {
			return fmt.Errorf("invalid repeated or self dependency %q for task %q", dep, id)
		}
		seen[dep] = true
		if err := evidence.reviewed(dep); err != nil {
			return err
		}
	}
	actual, err := evidence.checkout(tree)
	if err != nil {
		return err
	}
	access := configuredAccess(config)
	identity, err := identifyWorktree(actual.root)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	task.Tree, task.Branch, task.Start = actual.root, actual.branch, actual.head
	task.TreeIdentity = identity
	task.State, task.Deps = "reserved", slices.Clone(deps)
	task.Config, task.Access, task.Replaces, task.Handoff = slices.Clone(config), access, replaces, handoff
	task.CreatedAt, task.UpdatedAt = now, now
	if request.Route != nil {
		task.Route = &request.Route.Record
	}
	if request.Session != nil {
		admission := *request.Session
		if admission.InstructionDigest == "" {
			admission.InstructionDigest = InstructionDigest(brief)
		}
		var predecessor *Task
		if fallbackSource != nil {
			task.Session = fallbackSource.freshFallback(r, task, admission)
			// Use a clean snapshot of the verified destination after checkout drift.
			task.Handoff, err = snapshotHandoff(task.Tree, r.Repo)
			predecessor = fallbackSource
		} else {
			task.Session, predecessor, err = r.planSession(task, admission, now)
		}
		if err != nil {
			return err
		}
		if claimRoute != nil {
			if err := claimRoute(); err != nil {
				return err
			}
		}
		if task.Replaces == "" && predecessor != nil && predecessor.Command == nil {
			task.Objective = predecessor.Objective
		}
		if task.Session.Mode == SessionFallbackFresh {
			brief = sessionHandoff(task, predecessor, brief)
		}
		task.SaveSessionInstructionDigest(admission.InstructionDigest)
	}
	if owned, err := r.checkTreeOwnership(actual.root, access, workerOwnership); err != nil {
		return err
	} else if owned != identity {
		return SessionWorktreeChanged
	}
	if inFlight >= limit {
		return fmt.Errorf("run %q has reached its concurrency limit of %d", r.ID, limit)
	}
	task.SaveAttempt(task.Attempt, AttemptRecord{Evidence: AttemptEvidence{
		Producer:         request.Producer,
		Timing:           AttemptTiming{ReservedAt: now},
		ReservedRevision: actual.head,
		ReviewScope:      scope, TargetCandidate: target, Cause: task.Cause, Because: task.Because,
	}})
	if request.Route != nil {
		if err := r.claimRoute(task, request.Route); err != nil {
			return err
		}
		if request.Route.Previous != nil {
			brief = task.Handoff.routedBrief(brief, task, request.Route.Previous)
		}
		task.Route.ReservedBriefDigest = BriefContentDigest([]byte(brief))
	}
	path, err := writeBrief(r.dir, id, brief)
	if err != nil {
		return err
	}
	task.Brief = path
	r.Tasks[id] = task
	r.reserveReviewerLaunch(task)
	switch {
	case task.Cause == "infra_retry" && task.Replaces != "":
		r.RecordInfraRetry(task, "replacement", task.Because)
	case request.Route != nil && (request.Route.Record.Cause == string(StartupFailure) ||
		request.Route.Record.Cause == string(RateLimitReached) || request.Route.Record.Cause == string(HarnessUnavailable)):
		r.RecordInfraRetry(task, "route_retry", request.Route.Record.EvidenceRef)
	}
	return nil
}

func (task *Task) holdsSlot() bool {
	return task.Command == nil && task.holdsWorktree()
}

func (task *Task) holdsWorktree() bool {
	state := task.State
	if state == "stale" {
		state = task.StaleFrom
	}
	switch state {
	case "reserved", "active", "uncertain", "blocked":
		return true
	default:
		return false
	}
}

func writeBrief(dir, id, brief string) (string, error) {
	return publishPrivateFile(dir, id+"-*.brief", brief)
}

func publishPrivateFile(dir, pattern, content string) (string, error) {
	if err := checkRunDir(dir); err != nil {
		return "", err
	}
	// An interrupted update can leave an unreferenced file. A fresh filename
	// keeps a later update from overwriting data in the committed ledger.
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	path := file.Name()
	_, err = file.WriteString(content)
	if err := finishFile(file, err); err != nil {
		os.Remove(path)
		return "", err
	}
	if err := syncDir(dir); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// Retire releases a task's reservation after the caller verifies worker eligibility.
func (r *Run) Retire(id, reason string) error {
	if err := checkName(id); err != nil {
		return err
	}
	task := r.Tasks[id]
	if task == nil {
		return fmt.Errorf("unknown task %q", id)
	}
	if task.Command != nil {
		return fmt.Errorf("use command recover for task %q", id)
	}
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("task %q needs a retirement reason", id)
	}
	switch task.State {
	case "reserved", "active", "blocked", "uncertain", "failed", "stale":
	default:
		return fmt.Errorf("cannot retire task %q in state %s", id, task.State)
	}
	task.State, task.Blocker = "retired", reason
	task.UpdatedAt = time.Now().UTC()
	return nil
}

// Review records the explicitly supplied full HEAD of a reported task.
func (r *Run) Review(id, revision string) error {
	return r.RecordDisposition(id, DispositionRequest{Revision: revision})
}

func (r *Run) acceptReview(task *Task, revision string) error {
	id := task.ID
	evidence := newEvidence(r)
	actual, err := evidence.taskCheckout(task)
	if err != nil {
		return err
	}
	if revision != actual.head {
		return fmt.Errorf("task %q review revision %q does not match HEAD %s", id, revision, actual.head)
	}
	if err := evidence.dependencies(task); err != nil {
		return err
	}
	task.Reviewed = actual.head
	task.State = "reviewed"
	task.StaleFrom = ""
	task.StaleReason = ""
	now := time.Now().UTC()
	task.UpdatedAt = now
	record := task.Attempts[task.Attempt]
	if record.Evidence.Timing.AcceptedAt.IsZero() {
		record.Evidence.Timing.AcceptedAt = now
		task.SaveAttempt(task.Attempt, record)
	}
	return nil
}

type checkoutResult struct {
	value checkout
	err   error
}

var errCheckoutProbe = errors.New("could not verify Git checkout")

type reviewKey struct {
	id     string
	strict bool
}

type gitEvidence struct {
	run       *Run
	checkouts map[string]checkoutResult
	reviews   map[reviewKey]error
	strict    bool
	ctx       context.Context
}

func newEvidence(r *Run) *gitEvidence {
	return &gitEvidence{
		run: r, checkouts: make(map[string]checkoutResult), reviews: make(map[reviewKey]error),
	}
}

func (e *gitEvidence) checkout(tree string) (checkout, error) {
	result, ok := e.checkouts[tree]
	if !ok {
		if e.strict {
			result.value, result.err = checkedCommandCheckout(e.ctx, tree)
		} else {
			result.value, result.err = readCheckout(tree)
		}
		if result.value.common != "" && !samePath(result.value.common, e.run.Repo) {
			result.err = fmt.Errorf("worktree %q belongs to Git repository %q, expected %q", tree, result.value.common, e.run.Repo)
		} else if result.err != nil && !errors.Is(result.err, errInvalidCheckout) && !errors.Is(result.err, errCommandCheckout) {
			result.err = fmt.Errorf("%w: %w", errCheckoutProbe, result.err)
		}
		e.checkouts[tree] = result
	}
	return result.value, result.err
}

func (e *gitEvidence) taskCheckout(task *Task) (checkout, error) {
	actual, err := e.checkout(task.Tree)
	if err != nil && !errors.Is(err, errCheckoutProbe) && !samePath(actual.common, e.run.Repo) {
		return checkout{}, err
	}
	if (actual.root != "" && task.Tree != actual.root) ||
		(actual.branch != "" && task.Branch != actual.branch) {
		return checkout{}, fmt.Errorf("task %q worktree or branch changed (found %q on %q)", task.ID, actual.root, actual.branch)
	}
	return actual, err
}

// ProbeTaskRevision returns the observed HEAD of the recorded checkout, or an
// empty revision when the checkout cannot be verified. Call before locking.
func ProbeTaskRevision(runID string, task *Task) string {
	run, err := Load(runID)
	if err != nil {
		return ""
	}
	actual, err := newEvidence(run).taskCheckout(task)
	if err != nil {
		return ""
	}
	if task.TreeIdentity != (worktreeIdentity{}) {
		identity, err := identifyWorktree(actual.root)
		if err != nil || identity != task.TreeIdentity {
			return ""
		}
	}
	return actual.head
}

func (e *gitEvidence) dependencies(task *Task) error {
	for _, id := range task.Deps {
		if err := e.reviewed(id); err != nil {
			return fmt.Errorf("dependency %q of task %q: %w", id, task.ID, err)
		}
	}
	return nil
}

func (e *gitEvidence) reviewed(id string) error {
	key := reviewKey{id, e.strict}
	if err, ok := e.reviews[key]; ok {
		return err
	}
	// A review is valid only after every ancestor has been checked.
	e.reviews[key] = fmt.Errorf("cyclic dependency at task %q", id)
	err := e.checkReview(id)
	e.reviews[key] = err
	return err
}

func (e *gitEvidence) checkReview(id string) error {
	task := e.run.Tasks[id]
	if task == nil {
		return fmt.Errorf("missing dependency %q", id)
	}
	if task.Command != nil {
		return e.checkCommandReview(task)
	}
	if task.State != "reviewed" || task.Reviewed == "" || strings.TrimSpace(task.Report) == "" {
		return fmt.Errorf("task %q has no accepted review", id)
	}
	actual, err := e.taskCheckout(task)
	if err != nil {
		return err
	}
	if task.Reviewed != actual.head {
		return fmt.Errorf("task %q reviewed %s, current HEAD is %s", id, task.Reviewed, actual.head)
	}
	return e.dependencies(task)
}

// FollowUp reserves the next attempt inside UpdateWithStateLock.
func (r *Run) FollowUp(task *Task, brief, overBudget string, attribution ...AttemptAttribution) error {
	if task.Command != nil {
		return fmt.Errorf("command task %q has only one attempt", task.ID)
	}
	var options AttemptAttribution
	if len(attribution) != 0 {
		options = attribution[0]
	}
	r.ObserveReviewerLaunch(task, false)
	previous := task.Attempts[task.Attempt]
	scope, target, err := r.reviewTarget(task, options, previous.Evidence)
	if err != nil {
		return err
	}
	if err := r.reserveReviewRound(task, overBudget, scope, target); err != nil {
		return err
	}
	path, err := writeBrief(r.dir, task.ID, brief)
	if err != nil {
		return err
	}
	previous.Brief = task.Brief
	task.SaveAttempt(task.Attempt, previous)
	task.Brief = path
	task.Attempt++
	task.Cause, task.Because = options.Cause, options.Because
	if task.Route != nil {
		route := *task.Route
		route.ReservedBriefDigest = BriefContentDigest([]byte(brief))
		task.Route = &route
	}
	task.SaveAttempt(task.Attempt, AttemptRecord{Evidence: AttemptEvidence{
		Producer:    previous.Evidence.Producer,
		ReviewScope: scope, TargetCandidate: target, Cause: options.Cause, Because: options.Because,
		Timing: AttemptTiming{ReservedAt: time.Now().UTC()},
	}})
	if options.Cause == "infra_retry" {
		r.RecordInfraRetry(task, "follow_up", options.Because)
	}
	if task.Reviews != "" {
		task.Report = ""
	}
	r.reserveReviewerLaunch(task)
	return nil
}
