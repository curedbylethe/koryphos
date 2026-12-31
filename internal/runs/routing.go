package runs

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/curedbylethe/koryphos/internal/profile"
)

const RouteVersion = 1

type RouteOutcome string

const (
	HarnessUnavailable     RouteOutcome = "harness_unavailable"
	AuthPermissionRequired RouteOutcome = "auth_or_permission_required"
	RateLimitReached       RouteOutcome = "rate_limit_reached"
	StartupFailure         RouteOutcome = "startup_failure"
	UnconfirmedDelivery    RouteOutcome = "unconfirmed_delivery"
	UncertainExecution     RouteOutcome = "uncertain_execution"
	VerificationFailure    RouteOutcome = "verification_failure"
	ConfirmedDefect        RouteOutcome = "confirmed_defect"
	AmbiguousRequirements  RouteOutcome = "ambiguous_requirements"
	ArchitecturalBlocker   RouteOutcome = "architectural_blocker"
)

// RouteEvidence describes independently observed facts about an outcome.
// A worker's report or a substring from its screen is insufficient evidence.
type RouteEvidence struct {
	Outcome            RouteOutcome `json:"outcome,omitempty"`
	Reference          string       `json:"evidence_ref,omitempty"`
	Confirmed          bool         `json:"confirmed,omitempty"`
	Preflight          bool         `json:"preflight,omitempty"`
	DeliveryUncertain  bool         `json:"delivery_uncertain,omitempty"`
	ExecutionUncertain bool         `json:"execution_uncertain,omitempty"`
	BeforeDelivery     bool         `json:"before_delivery,omitempty"`
	Stopped            bool         `json:"stopped,omitempty"`
	Reconciled         bool         `json:"reconciled,omitempty"`
	QuotaScopeVerified bool         `json:"quota_scope_verified,omitempty"`
	AccountBinding     string       `json:"account_binding,omitempty"`
	CooldownUntil      time.Time    `json:"cooldown_until,omitzero"`
	ManagerConfirmed   bool         `json:"manager_confirmed,omitempty"`
	ReviewEscalation   bool         `json:"review_escalation,omitempty"`
}

func ValidRouteOutcome(outcome RouteOutcome) bool {
	switch outcome {
	case HarnessUnavailable, AuthPermissionRequired, RateLimitReached, StartupFailure,
		UnconfirmedDelivery, UncertainExecution, VerificationFailure, ConfirmedDefect,
		AmbiguousRequirements, ArchitecturalBlocker:
		return true
	default:
		return false
	}
}

// ClassifyRouteOutcome gives unresolved delivery and execution precedence over
// a more specific trigger. A launch error alone cannot confirm a stopped worker.
func ClassifyRouteOutcome(e RouteEvidence) RouteOutcome {
	switch {
	case e.DeliveryUncertain:
		return UnconfirmedDelivery
	case e.ExecutionUncertain:
		return UncertainExecution
	case e.Outcome == StartupFailure && !(e.Confirmed && e.BeforeDelivery && e.Stopped):
		return UncertainExecution
	case ValidRouteOutcome(e.Outcome):
		return e.Outcome
	default:
		return ""
	}
}

// RouteTransition returns the action authorized by policy and evidence. The
// caller must still check ordered candidates and permission continuity.
func RouteTransition(policy profile.RoutePolicy, explicit bool, remaining int, e RouteEvidence, now time.Time) string {
	if remaining <= 0 {
		return "stop"
	}
	switch ClassifyRouteOutcome(e) {
	case HarnessUnavailable:
		if !explicit && e.Confirmed && e.Preflight && policy.OnUnavailable == "fallback" {
			return "fallback"
		}
	case StartupFailure:
		if !explicit && (policy.OnStartupFailure == "retry" || policy.OnStartupFailure == "fallback") {
			return policy.OnStartupFailure
		}
	case RateLimitReached:
		if !explicit && e.Confirmed && e.Reconciled && e.Stopped && e.QuotaScopeVerified && e.AccountBinding != "" &&
			!e.CooldownUntil.IsZero() && !now.Before(e.CooldownUntil) && policy.OnRateLimit == "fallback" {
			return "fallback"
		}
	case ConfirmedDefect:
		if e.Confirmed && e.ManagerConfirmed && e.Reference != "" && policy.OnDefect == "escalate" {
			return "escalate"
		}
	case "":
		if e.ReviewEscalation && e.ManagerConfirmed && e.Reference != "" && policy.OnReviewEscalation == "escalate" {
			return "escalate"
		}
	}
	return "stop"
}

type RouteRecord struct {
	Version         int                 `json:"version"`
	ID              string              `json:"route_id"`
	Objective       string              `json:"objective"`
	Category        string              `json:"category"`
	Phase           string              `json:"phase"`
	Policy          profile.RoutePolicy `json:"policy"`
	CandidateOrder  []string            `json:"candidate_order"`
	CandidateIndex  int                 `json:"candidate_index"`
	SelectedProfile string              `json:"selected_profile"`
	SelectionSource string              `json:"selection_source"`
	ExplicitProfile bool                `json:"explicit_profile,omitempty"`
	Settings        profile.Settings    `json:"settings"`
	Sources         map[string]string   `json:"sources"`
	PreflightSkips  []string            `json:"preflight_skips,omitempty"`
	AttemptBudget   int                 `json:"attempt_budget"`
	AttemptsUsed    int                 `json:"attempts_used"`
	VisitedNodes    []string            `json:"visited_nodes"`
	AccountBinding  string              `json:"account_binding,omitempty"`
	Predecessor     string              `json:"predecessor,omitempty"`
	LaunchClaimID   string              `json:"launch_claim_id"`
	Cause           string              `json:"cause,omitempty"`
	BriefDigest     string              `json:"brief_digest,omitempty"` // Original instruction for attempt 1.
	EvidenceRef     string              `json:"evidence_ref,omitempty"`

	InheritedAccountBinding string `json:"inherited_account_binding,omitempty"`

	ReservedBriefDigest     string          `json:"reserved_brief_digest,omitempty"` // Exact contents of the current attempt's brief.
	AttemptBriefDigests     map[int]string  `json:"attempt_brief_digests,omitempty"`
	UnconfirmedBriefDigests map[string]bool `json:"unconfirmed_brief_digests"`         // Nil in records written before delivery tracking.
	DeliveryReconciliation  string          `json:"delivery_reconciliation,omitempty"` // Evidence for clearing BriefDigest.
}

// InstructionDigest identifies the original brief before profile text or a handoff is added.
func InstructionDigest(brief string) string {
	return BriefContentDigest([]byte(strings.TrimSpace(brief)))
}

// BriefContentDigest identifies the exact bytes saved for dispatch.
func BriefContentDigest(brief []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(brief))
}

func (task *Task) InstructionDigest() string {
	return task.InstructionDigestForAttempt(task.Attempt)
}

func (task *Task) InstructionDigestForAttempt(attempt int) string {
	if task.Route == nil {
		return ""
	}
	if digest := task.Route.AttemptBriefDigests[attempt]; digest != "" {
		return digest
	}
	if attempt == 1 {
		return task.Route.BriefDigest
	}
	return ""
}

// SaveInstructionDigest records the current attempt's original brief in the route snapshot.
func (task *Task) SaveInstructionDigest(digest string) {
	if task.Route == nil {
		return
	}
	record := *task.Route
	record.AttemptBriefDigests = make(map[int]string, len(task.Route.AttemptBriefDigests)+1)
	maps.Copy(record.AttemptBriefDigests, task.Route.AttemptBriefDigests)
	record.AttemptBriefDigests[task.Attempt] = digest
	task.Route = &record
}

type RouteDecision struct {
	Version     int                `json:"version"`
	RouteID     string             `json:"route_id"`
	Objective   string             `json:"objective"`
	Task        string             `json:"task,omitempty"`
	Predecessor string             `json:"predecessor,omitempty"`
	Successor   string             `json:"successor,omitempty"`
	Category    string             `json:"category"`
	Phase       string             `json:"phase"`
	Candidate   string             `json:"candidate,omitempty"`
	Profile     *profile.Candidate `json:"effective,omitempty"`
	Action      string             `json:"action"`
	Reason      string             `json:"reason"`
	Evidence    RouteEvidence      `json:"evidence,omitzero"`
	Remaining   int                `json:"remaining_attempts"`
}

type RouteAdmission struct {
	Record    RouteRecord
	Decisions []RouteDecision
	Previous  *Task // Snapshot used to authorize the transition, if any.
	Evidence  RouteEvidence
	Action    string // retry, fallback, escalate, or empty for a manual start.
}

func (r *Run) checkRouteAdmission(request Reservation) (release func(), err error) {
	admission := request.Route
	if admission == nil {
		return func() {}, nil
	}
	record := admission.Record
	if record.Version != RouteVersion || record.AttemptBudget <= 0 ||
		record.CandidateIndex < 0 || record.CandidateIndex >= len(record.CandidateOrder) ||
		record.CandidateOrder[record.CandidateIndex] != record.SelectedProfile {
		return nil, errors.New("invalid routing reservation")
	}
	if request.Replaces == "" {
		if admission.Previous != nil || admission.Action != "" {
			return nil, errors.New("route continuation requires a predecessor")
		}
		return func() {}, nil
	}
	source, taskID, release, err := r.lockRoutePredecessor(request.Replaces)
	if err != nil {
		return nil, err
	}
	unlock := release
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	ref := source.ID + "/" + taskID
	previous := source.Tasks[taskID]
	if previous == nil || !reflect.DeepEqual(previous, admission.Previous) || previous.holdsWorktree() {
		return nil, errors.New("routed predecessor changed or still holds its worktree")
	}
	if previous.Route == nil || previous.Route.Version != RouteVersion {
		return nil, errors.New("routed continuation requires a versioned predecessor")
	}
	prior := previous.Route
	if prior.ID != record.ID || prior.AttemptsUsed >= prior.AttemptBudget ||
		record.AttemptBudget > prior.AttemptBudget || prior.AttemptsUsed >= record.AttemptBudget {
		return nil, errors.New("route attempt budget exhausted or changed")
	}
	if admission.Action != "" {
		action := RouteTransition(prior.Policy, prior.ExplicitProfile || record.ExplicitProfile, record.AttemptBudget-prior.AttemptsUsed, admission.Evidence, time.Now())
		if action == "stop" || action != admission.Action {
			return nil, errors.New("recorded route policy does not authorize this transition")
		}
		if action == "retry" || action == "fallback" {
			if record.Phase != prior.Phase || record.Category != prior.Category ||
				!slices.Equal(record.CandidateOrder, prior.CandidateOrder) ||
				(action == "retry" && record.CandidateIndex != prior.CandidateIndex) ||
				(action == "fallback" && record.CandidateIndex <= prior.CandidateIndex) ||
				!samePath(request.Tree, previous.Tree) {
				return nil, errors.New("automatic route transition must preserve the checkout and candidate order")
			}
			if admission.Evidence.Outcome == RateLimitReached &&
				(record.AccountBinding != admission.Evidence.AccountBinding || prior.AccountBinding != record.AccountBinding) {
				return nil, errors.New("rate limit scope does not match the candidate account binding")
			}
		} else if request.Brief == "" || previous.Brief == "" {
			return nil, errors.New("phase escalation requires a bounded new brief")
		}
	}
	var successor string
	if err := r.eachRun(func(run *Run) {
		for _, task := range run.Tasks {
			if task.Replaces == ref {
				successor = run.ID + "/" + task.ID
			}
		}
	}); err != nil {
		return nil, err
	}
	if successor != "" {
		return nil, fmt.Errorf("routed predecessor %q already has successor %q. Use resume to reconcile its launch", ref, successor)
	}
	return release, nil
}

func (r *Run) lockRoutePredecessor(ref string) (*Run, string, func(), error) {
	runID, taskID, qualified := strings.Cut(ref, "/")
	if !qualified || runID == r.ID {
		return r, runTaskID(ref), func() {}, nil
	}
	dir, err := Dir(runID)
	if err != nil {
		return nil, "", nil, err
	}
	if err := checkRunDir(dir); err != nil {
		return nil, "", nil, err
	}
	lock, err := lockRun(dir)
	if err != nil {
		return nil, "", nil, err
	}
	source, err := readRun(dir, runID)
	if err != nil {
		lock.Close()
		return nil, "", nil, err
	}
	return source, taskID, func() { lock.Close() }, nil
}

func runTaskID(ref string) string {
	if _, id, qualified := strings.Cut(ref, "/"); qualified {
		return id
	}
	return ref
}

func (r *Run) claimRoute(task *Task, admission *RouteAdmission) error {
	record := admission.Record
	record.Objective = task.Objective
	record.Predecessor = task.Replaces
	record.LaunchClaimID = r.ID + "/" + task.ID
	record.AttemptsUsed = 1
	node := record.Category + "/" + record.Phase
	record.VisitedNodes = []string{node}
	if prior := admission.Previous; prior != nil {
		record.AttemptsUsed += prior.Route.AttemptsUsed
		record.VisitedNodes = slices.Clone(prior.Route.VisitedNodes)
		if record.UnconfirmedBriefDigests == nil {
			record.UnconfirmedBriefDigests = maps.Clone(prior.Route.UnconfirmedBriefDigests)
		}
		if admission.Action == "escalate" {
			if slices.Contains(record.VisitedNodes, node) {
				return errors.New("route escalation revisits a recorded phase")
			}
			record.VisitedNodes = append(record.VisitedNodes, node)
		}
		automatic := admission.Action == "retry" || admission.Action == "fallback"
		if (automatic || prior.Reviews != "") && (task.Handoff.Head != prior.Start || task.Start != prior.Start) {
			return errors.New("routed replacement requires the predecessor's recorded revision")
		}
		if automatic && (task.Branch != prior.Branch || task.TreeIdentity != prior.TreeIdentity) {
			return errors.New("automatic routed replacement requires the predecessor's recorded checkout")
		}
	}
	if record.UnconfirmedBriefDigests == nil {
		record.UnconfirmedBriefDigests = make(map[string]bool)
	}
	for _, candidate := range append(slices.Clone(record.PreflightSkips), record.SelectedProfile) {
		visited := node + "#" + candidate
		if !slices.Contains(record.VisitedNodes, visited) {
			record.VisitedNodes = append(record.VisitedNodes, visited)
		}
	}
	task.Route = &record
	for _, decision := range admission.Decisions {
		decision.RouteID, decision.Objective, decision.Predecessor = record.ID, task.Objective, task.Replaces
		r.RouteDecisions = append(r.RouteDecisions, decision)
	}
	r.RouteDecisions = append(r.RouteDecisions, RouteDecision{
		Version: RouteVersion, RouteID: record.ID, Objective: task.Objective, Task: task.ID,
		Predecessor: task.Replaces, Successor: record.LaunchClaimID, Category: record.Category, Phase: record.Phase,
		Candidate: record.SelectedProfile, Action: "launch_claimed", Reason: record.SelectionSource,
		Evidence: admission.Evidence, Remaining: record.AttemptBudget - record.AttemptsUsed,
	})
	return nil
}

// LogRouteDecisions records a stop even if preflight did not reserve any task.
func LogRouteDecisions(runID string, decisions []RouteDecision) error {
	if len(decisions) == 0 {
		return nil
	}
	_, err := UpdateWithStateLock(runID, func(run *Run) error {
		run.RouteDecisions = append(run.RouteDecisions, decisions...)
		return nil
	})
	return err
}

func (r *Run) AddRouteOutcome(task *Task, evidence RouteEvidence, action, reason string) {
	if task.Route == nil {
		return
	}
	record := task.Route
	evidence.Outcome = ClassifyRouteOutcome(evidence)
	r.RouteDecisions = append(r.RouteDecisions, RouteDecision{
		Version: RouteVersion, RouteID: record.ID, Objective: task.Objective, Task: task.ID,
		Category: record.Category, Phase: record.Phase, Candidate: record.SelectedProfile,
		Action: action, Reason: reason, Evidence: evidence, Remaining: record.AttemptBudget - record.AttemptsUsed,
	})
}
