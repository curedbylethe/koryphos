package runs

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const operatorAttested = "operator_attested"

type RunAttribution struct {
	SchemaVersion        int                        `json:"schema_version"`
	NextOrder            uint64                     `json:"next_order"`
	Candidates           map[string]ReviewCandidate `json:"candidates,omitempty"`
	Dispositions         []ReviewDisposition        `json:"dispositions,omitempty"`
	Defects              []ConfirmedDefectRecord    `json:"defects,omitempty"`
	Retries              []InfraRetry               `json:"retries,omitempty"`
	ReviewerLaunches     []ReviewerLaunch           `json:"reviewer_launches,omitempty"`
	Exceptions           []MaintainerException      `json:"exceptions,omitempty"`
	Acceptances          []CanonicalAcceptance      `json:"acceptances,omitempty"`
	PostAcceptanceChecks []PostAcceptanceCheck      `json:"post_acceptance_checks,omitempty"`
}

type AttributionEvent struct {
	ID        string    `json:"id"`
	Order     uint64    `json:"order"`
	At        time.Time `json:"at"`
	Objective string    `json:"objective"`
}

type ReviewCandidate struct {
	AttributionEvent
	ProducerTask  string `json:"producer_task"`
	Profile       string `json:"profile,omitempty"`
	Harness       string `json:"harness,omitempty"`
	Category      string `json:"category,omitempty"`
	RouteSource   string `json:"route_source,omitempty"`
	Revision      string `json:"revision"`
	Clean         bool   `json:"clean"`
	InheritedFrom string `json:"inherited_from,omitempty"`
}

type ReviewDisposition struct {
	AttributionEvent
	CandidateID         string   `json:"candidate_id,omitempty"`
	TaskID              string   `json:"task_id"`
	ReviewedRevision    string   `json:"reviewed_revision"`
	Scope               string   `json:"scope"`
	Decision            string   `json:"decision"`
	ReviewerTask        string   `json:"reviewer_task,omitempty"`
	ReviewerAttempt     int      `json:"reviewer_attempt,omitempty"`
	ReviewerProfile     string   `json:"reviewer_profile,omitempty"`
	ReviewerCategory    string   `json:"reviewer_category,omitempty"`
	ReviewerRouteSource string   `json:"reviewer_route_source,omitempty"`
	FindingIDs          []string `json:"finding_ids,omitempty"`
	Reason              string   `json:"reason,omitempty"`
	Rule                string   `json:"rule,omitempty"`
	Authority           string   `json:"authority"`
	OperationID         string   `json:"operation_id,omitempty"`
	OperationDigest     string   `json:"operation_digest,omitempty"`
}

type ConfirmedDefectRecord struct {
	Objective         string    `json:"objective"`
	FindingID         string    `json:"finding_id"`
	CandidateID       string    `json:"candidate_id"`
	DispositionID     string    `json:"disposition_id"`
	ReviewedRevision  string    `json:"reviewed_revision"`
	OriginAttempt     string    `json:"origin_attempt"`
	OriginProfile     string    `json:"origin_profile,omitempty"`
	OriginCategory    string    `json:"origin_category,omitempty"`
	OriginRouteSource string    `json:"origin_route_source,omitempty"`
	ConfirmedAt       time.Time `json:"confirmed_at"`
}

type InfraRetry struct {
	AttributionEvent
	TaskID      string `json:"task_id"`
	Attempt     int    `json:"attempt"`
	TriggerRef  string `json:"trigger_ref"`
	Kind        string `json:"kind"`
	Profile     string `json:"profile,omitempty"`
	Category    string `json:"category,omitempty"`
	RouteSource string `json:"route_source,omitempty"`
}

type ReviewerLaunch struct {
	AttributionEvent
	TaskID      string `json:"task_id"`
	Attempt     int    `json:"attempt"`
	CandidateID string `json:"candidate_id,omitempty"`
	Scope       string `json:"scope"`
	Profile     string `json:"profile,omitempty"`
	Harness     string `json:"harness,omitempty"`
	Category    string `json:"category,omitempty"`
	RouteSource string `json:"route_source,omitempty"`
	Outcome     string `json:"outcome"`
	Reason      string `json:"reason,omitempty"`
}

type MaintainerException struct {
	AttributionEvent
	TaskID        string `json:"task_id"`
	CandidateID   string `json:"candidate_id,omitempty"`
	Rule          string `json:"rule"`
	Reason        string `json:"reason"`
	Scope         string `json:"scope"`
	Authority     string `json:"authority"`
	DispositionID string `json:"disposition_id,omitempty"`
}

type CanonicalAcceptance struct {
	AttributionEvent
	CandidateID   string `json:"candidate_id,omitempty"`
	TaskID        string `json:"task_id"`
	Revision      string `json:"revision"`
	DispositionID string `json:"disposition_id"`
	Scope         string `json:"scope"`
	Authority     string `json:"authority"`
	Legacy        bool   `json:"legacy"`
}

type PostAcceptanceCheck struct {
	AttributionEvent
	AcceptanceID     string `json:"acceptance_id"`
	TaskID           string `json:"task_id"`
	AcceptedRevision string `json:"accepted_revision"`
	ObservedRevision string `json:"observed_revision,omitempty"`
	State            string `json:"state"`
	DirtyPathsCount  int    `json:"dirty_paths_count"`
	Source           string `json:"source"`
	Detail           string `json:"detail,omitempty"`
}

func (r *Run) attributionEvent(kind, objective string) AttributionEvent {
	if r.Attribution == nil {
		r.Attribution = &RunAttribution{SchemaVersion: 1, NextOrder: 1}
	}
	order := max(r.Attribution.NextOrder, 1)
	r.Attribution.NextOrder = order + 1
	return AttributionEvent{
		ID: fmt.Sprintf("%s/%s/%d", r.ID, kind, order), Order: order,
		At: time.Now().UTC(), Objective: objective,
	}
}

func (r *Run) cleanRevision(task *Task, revision string) error {
	if !fullRevision.MatchString(revision) {
		return errors.New("revision must be a full 40-character Git SHA")
	}
	evidence := newEvidence(r)
	actual, err := evidence.taskCheckout(task)
	if err != nil {
		return err
	}
	if !strings.EqualFold(actual.head, revision) {
		return fmt.Errorf("task %q revision %q does not match HEAD %s", task.ID, revision, actual.head)
	}
	dirty, _, err := worktreeDirty(actual.root)
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("task %q requires a clean working tree", task.ID)
	}
	// Detect a checkout change between verifying HEAD and reading status.
	after, err := newEvidence(r).taskCheckout(task)
	if err != nil {
		return err
	}
	if after != actual {
		return fmt.Errorf("task %q checkout changed during verification", task.ID)
	}
	return nil
}

func (r *Run) candidate(id string) ReviewCandidate {
	if r.Attribution == nil {
		return ReviewCandidate{}
	}
	return r.Attribution.Candidates[id]
}

func (r *Run) PublishCandidate(task *Task, revision string) error {
	if task.Command != nil || task.Reviews != "" || task.NonReview {
		return fmt.Errorf("task %q does not produce a review candidate", task.ID)
	}
	if err := r.cleanRevision(task, revision); err != nil {
		return err
	}
	revision = strings.ToLower(revision)
	candidate := r.candidate(task.CandidateID)
	if candidate.Revision != revision || !candidate.Clean {
		var err error
		candidate, err = r.inheritedCandidate(task, revision)
		if err != nil {
			return err
		}
	}
	entry := task.Attempts[task.Attempt]
	if candidate.ID == "" {
		p := entry.Evidence.Producer
		candidate = ReviewCandidate{
			AttributionEvent: r.attributionEvent("candidate", task.Objective),
			ProducerTask:     fmt.Sprintf("%s/%s/%d", r.ID, task.ID, task.Attempt),
			Profile:          p.Profile, Harness: p.Harness, Category: p.Category, RouteSource: p.RouteSource,
			Revision: revision, Clean: true,
		}
	} else if r.candidate(candidate.ID).ID == "" {
		// The alias retains the original event identity and producer provenance.
		if r.Attribution == nil {
			r.Attribution = &RunAttribution{SchemaVersion: 1, NextOrder: 1}
		}
	}
	if r.Attribution.Candidates == nil {
		r.Attribution.Candidates = make(map[string]ReviewCandidate)
	}
	if existing := r.candidate(candidate.ID); existing.ID == "" ||
		(existing.InheritedFrom == "" && candidate.InheritedFrom != "") {
		r.Attribution.Candidates[candidate.ID] = candidate
	}
	task.CandidateID, task.ReportedRevision = candidate.ID, revision
	entry.Evidence.CandidateID, entry.Evidence.ReportedRevision = candidate.ID, revision
	task.SaveAttempt(task.Attempt, entry)
	return nil
}

func (r *Run) inheritedCandidate(task *Task, revision string) (ReviewCandidate, error) {
	seen := make(map[string]bool)
	for ref := task.Replaces; ref != "" && !seen[ref]; {
		seen[ref] = true
		sourceID, taskID, ok := strings.Cut(ref, "/")
		if !ok {
			break
		}
		source := r
		if sourceID != r.ID {
			var err error
			source, err = Load(sourceID)
			if err != nil {
				return ReviewCandidate{}, err
			}
		}
		previous := source.Tasks[taskID]
		if previous == nil || previous.Objective != task.Objective {
			break
		}
		if inherited := source.candidate(previous.CandidateID); inherited.ID != "" {
			if inherited.Clean && inherited.Revision == revision && inherited.Objective == task.Objective {
				inherited.InheritedFrom = ref
				return inherited, nil
			}
			break
		}
		// A replacement that never reported did not present a new candidate.
		if strings.TrimSpace(previous.Report) != "" {
			break
		}
		ref = previous.Replaces
	}
	return ReviewCandidate{}, nil
}

type AttemptAttribution struct {
	Scope, Candidate, Cause, Because string
}

func (r *Run) reviewTarget(task *Task, options AttemptAttribution, previous AttemptEvidence) (string, string, error) {
	if task.Reviews == "" {
		if options.Scope != "" || options.Candidate != "" {
			return "", "", errors.New("-review-scope and -candidate require a reviewer task")
		}
		return "", "", nil
	}
	scope := options.Scope
	if scope == "" {
		scope = previous.ReviewScope
		if scope == "" {
			scope = "unspecified"
		}
	}
	if scope != "full" && scope != "targeted" && (scope != "unspecified" || options.Scope != "") {
		return "", "", errors.New("-review-scope must be full or targeted")
	}
	target := r.Tasks[task.Reviews]
	if options.Candidate == "" {
		if previous.TargetCandidate != "" {
			return scope, previous.TargetCandidate, nil
		}
		return scope, target.CandidateID, nil
	}
	if c := r.candidate(options.Candidate); c.ID != "" && c.Objective == task.Objective {
		return scope, c.ID, nil
	}
	var candidate string
	ambiguous := false
	if err := r.eachRun(func(source *Run) {
		if source.Repo != r.Repo || source.Attribution == nil {
			return
		}
		for _, c := range source.Attribution.Candidates {
			if c.Objective == task.Objective && (c.ID == options.Candidate ||
				fullRevision.MatchString(options.Candidate) && strings.EqualFold(c.Revision, options.Candidate)) {
				ambiguous = ambiguous || (candidate != "" && candidate != c.ID)
				candidate = c.ID
			}
		}
	}); err != nil {
		return "", "", err
	}
	if ambiguous {
		return "", "", errors.New("ambiguous candidate revision, use a candidate ID")
	}
	if candidate == "" {
		return "", "", fmt.Errorf("unknown candidate %q for objective %q", options.Candidate, task.Objective)
	}
	return scope, candidate, nil
}

func (r *Run) reserveReviewerLaunch(task *Task) {
	if task.Reviews == "" {
		return
	}
	e := task.Attempts[task.Attempt].Evidence
	p := e.Producer
	event := r.attributionEvent("reviewer-launch", task.Objective)
	r.Attribution.ReviewerLaunches = append(r.Attribution.ReviewerLaunches, ReviewerLaunch{
		AttributionEvent: event, TaskID: task.ID, Attempt: task.Attempt,
		CandidateID: e.TargetCandidate, Scope: e.ReviewScope, Profile: p.Profile,
		Harness: p.Harness, Category: p.Category, RouteSource: p.RouteSource, Outcome: "unresolved",
	})
}

// ObserveReviewerLaunch updates the reservation using confirmed delivery or exit evidence.
func (r *Run) ObserveReviewerLaunch(task *Task, startupFailed bool) bool {
	if r.Attribution == nil || task.Reviews == "" {
		return false
	}
	for i := len(r.Attribution.ReviewerLaunches) - 1; i >= 0; i-- {
		launch := &r.Attribution.ReviewerLaunches[i]
		if launch.TaskID != task.ID || launch.Attempt != task.Attempt {
			continue
		}
		if launch.Outcome == "unresolved" {
			if !task.Attempts[task.Attempt].Evidence.Timing.Delivered.At.IsZero() ||
				task.Attempts[task.Attempt].Response != nil {
				launch.Outcome = "started"
				return true
			}
			if startupFailed {
				launch.Outcome, launch.Reason = "startup_failed", "confirmed pre-delivery exit"
				return true
			}
		}
		break
	}
	return false
}

func (r *Run) RecordInfraRetry(task *Task, kind, trigger string) {
	p := task.Attempts[task.Attempt].Evidence.Producer
	event := r.attributionEvent("retry", task.Objective)
	r.Attribution.Retries = append(r.Attribution.Retries, InfraRetry{
		AttributionEvent: event, TaskID: task.ID, Attempt: task.Attempt, Kind: kind, TriggerRef: trigger,
		Profile: p.Profile, Category: p.Category, RouteSource: p.RouteSource,
	})
}

func (r *Run) recordException(task *Task, candidate, rule, reason, scope, disposition string) {
	event := r.attributionEvent("exception", task.Objective)
	r.Attribution.Exceptions = append(r.Attribution.Exceptions, MaintainerException{
		AttributionEvent: event, TaskID: task.ID, CandidateID: candidate, Rule: rule, Reason: reason,
		Scope: scope, Authority: operatorAttested, DispositionID: disposition,
	})
}

type DispositionRequest struct {
	Revision, Decision, Reviewer, Scope, Reason, Rule, OperationID string
	FindingIDs                                                     []string
	ExplicitAccept                                                 bool
}

func conclusive(decision string) bool {
	return decision == "accept" || decision == "changes_requested"
}

// RecordDisposition is called under the state lock so successor runs cannot
// concurrently publish conflicting decisions or duplicate confirmed findings.
func (r *Run) RecordDisposition(id string, request DispositionRequest) error {
	if err := checkName(id); err != nil {
		return err
	}
	task := r.Tasks[id]
	if task == nil {
		return fmt.Errorf("unknown task %q", id)
	}
	if task.Command != nil {
		return fmt.Errorf("use command accept for task %q", id)
	}
	if request.Decision == "" {
		request.Decision = "accept"
	}
	switch request.Decision {
	case "exception":
		if strings.TrimSpace(request.Rule) == "" || strings.TrimSpace(request.Reason) == "" {
			return errors.New("exception requires -rule and -reason")
		}
	case "accept", "changes_requested", "inconclusive", "escalate":
	default:
		return errors.New("invalid review decision")
	}
	if request.Scope != "" && request.Scope != "full" && request.Scope != "targeted" {
		return errors.New("-scope must be full or targeted")
	}
	if request.OperationID != "" && strings.TrimSpace(request.OperationID) == "" {
		return errors.New("-op-id requires an ID")
	}
	findings := slices.Clone(request.FindingIDs)
	for _, id := range findings {
		if strings.TrimSpace(id) == "" {
			return errors.New("-finding requires an ID")
		}
	}
	slices.Sort(findings)
	findings = slices.Compact(findings)
	legacy := request.Decision == "accept" && !request.ExplicitAccept && request.Scope == "" && request.Reviewer == ""
	if !legacy {
		request.Revision = strings.ToLower(request.Revision)
	}
	var operationDigest string
	if request.OperationID != "" {
		request.FindingIDs = findings
		payload, err := json.Marshal(request)
		if err != nil {
			return err
		}
		operationDigest = fmt.Sprintf("%x", sha256.Sum256(payload))
		var replay, conflict bool
		if err := r.eachRun(func(source *Run) {
			if source.Repo != r.Repo || source.Attribution == nil {
				return
			}
			for _, d := range source.Attribution.Dispositions {
				if d.OperationID != request.OperationID {
					continue
				}
				if source.ID == r.ID && d.TaskID == id && d.OperationDigest == operationDigest {
					replay = true
				} else {
					conflict = true
				}
			}
		}); err != nil {
			return err
		}
		if conflict {
			return fmt.Errorf("operation ID %q was already used with a different payload", request.OperationID)
		}
		if replay {
			return ErrUnchanged
		}
	}

	candidate := r.candidate(task.CandidateID)
	if legacy && candidate.Revision != request.Revision {
		candidate = ReviewCandidate{}
	}
	scope := request.Scope
	var reviewerEvidence AttemptEvidence
	var reviewerAttempt int
	reviewer := r.Tasks[request.Reviewer]
	if request.Reviewer != "" {
		if reviewer == nil || reviewer.Reviews != id || reviewer.Objective != task.Objective {
			return fmt.Errorf("task %q is not a reviewer for %q", request.Reviewer, id)
		}
		reviewerAttempt = reviewer.Attempt
		reviewerEvidence = reviewer.Attempts[reviewerAttempt].Evidence
		if conclusive(request.Decision) {
			entry := reviewer.Attempts[reviewerAttempt]
			if reviewerEvidence.Timing.Delivered.At.IsZero() && entry.Response == nil {
				return fmt.Errorf("reviewer %q has no confirmed delivery", request.Reviewer)
			}
			if reviewerEvidence.ReviewScope != "" && request.Scope != "" &&
				request.Scope != reviewerEvidence.ReviewScope {
				return fmt.Errorf("review scope %q conflicts with reviewer scope %q", request.Scope, reviewerEvidence.ReviewScope)
			}
		}
		if scope == "" {
			scope = reviewerEvidence.ReviewScope
		}
	}
	if scope == "" {
		scope = "unspecified"
	}
	var decided bool
	knownFindings := make(map[string]bool)
	visit := func(source *Run) {
		if source.Repo != r.Repo || source.Attribution == nil {
			return
		}
		for _, d := range source.Attribution.Dispositions {
			if d.CandidateID == candidate.ID && d.Scope == scope && conclusive(d.Decision) {
				decided = true
			}
		}
		for _, defect := range source.Attribution.Defects {
			if defect.Objective == task.Objective {
				knownFindings[defect.FindingID] = true
			}
		}
	}
	if candidate.ID != "" {
		if err := r.eachRun(visit); err != nil {
			return err
		}
	}
	if decided && conclusive(request.Decision) {
		return fmt.Errorf("candidate %q already has a conclusive %s disposition", candidate.ID, scope)
	}
	if reviewerEvidence.TargetCandidate != "" && reviewerEvidence.TargetCandidate != candidate.ID {
		return fmt.Errorf("reviewer %q targeted a different candidate", request.Reviewer)
	}

	if task.State != "reported" || strings.TrimSpace(task.Report) == "" {
		return fmt.Errorf("task %q requires an explicit report before review", id)
	}
	if candidate.ID == "" && (request.Decision == "changes_requested" ||
		request.Decision == "accept" && (request.Scope != "" || request.Reviewer != "")) {
		return errors.New("a review candidate is required, use worker report -revision")
	}
	if candidate.ID != "" && (request.Decision != "accept" || !legacy) {
		if candidate.Revision != request.Revision {
			return errors.New("review revision does not match the candidate revision")
		}
		if err := r.cleanRevision(task, request.Revision); err != nil {
			return err
		}
	}
	if !fullRevision.MatchString(request.Revision) {
		return errors.New("review requires a full 40-character Git SHA")
	}
	if request.Decision == "accept" {
		if err := r.acceptReview(task, request.Revision); err != nil {
			return err
		}
	}
	if candidate.Revision != request.Revision {
		candidate = ReviewCandidate{}
	}
	if reviewer != nil {
		r.ObserveReviewerLaunch(reviewer, false)
	}
	p := reviewerEvidence.Producer
	d := ReviewDisposition{
		AttributionEvent: r.attributionEvent("disposition", task.Objective),
		CandidateID:      candidate.ID, TaskID: id, ReviewedRevision: request.Revision, Scope: scope,
		Decision: request.Decision, ReviewerTask: request.Reviewer, ReviewerAttempt: reviewerAttempt,
		ReviewerProfile: p.Profile, ReviewerCategory: p.Category, ReviewerRouteSource: p.RouteSource,
		FindingIDs: findings, Reason: request.Reason, Rule: request.Rule,
		Authority: operatorAttested, OperationID: request.OperationID, OperationDigest: operationDigest,
	}
	r.Attribution.Dispositions = append(r.Attribution.Dispositions, d)
	if request.OperationID != "" {
		entry := task.Attempts[task.Attempt]
		entry.Evidence.OperationID = request.OperationID
		task.SaveAttempt(task.Attempt, entry)
	}
	switch d.Decision {
	case "accept":
		r.Attribution.Acceptances = append(r.Attribution.Acceptances, CanonicalAcceptance{
			AttributionEvent: r.attributionEvent("acceptance", task.Objective),
			CandidateID:      candidate.ID, TaskID: id, Revision: d.ReviewedRevision, DispositionID: d.ID,
			Scope: scope, Authority: operatorAttested, Legacy: candidate.ID == "",
		})
	case "changes_requested":
		for _, finding := range findings {
			if !knownFindings[finding] {
				r.Attribution.Defects = append(r.Attribution.Defects, ConfirmedDefectRecord{
					Objective: task.Objective, FindingID: finding, CandidateID: candidate.ID,
					DispositionID: d.ID, ReviewedRevision: d.ReviewedRevision, OriginAttempt: candidate.ProducerTask,
					OriginProfile: candidate.Profile, OriginCategory: candidate.Category,
					OriginRouteSource: candidate.RouteSource, ConfirmedAt: d.At,
				})
			}
		}
	case "exception":
		r.recordException(task, candidate.ID, request.Rule, request.Reason, scope, d.ID)
	}
	return nil
}
