package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/curedbylethe/koryphos/internal/profile"
	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

type routeFlags struct {
	invocation, worker    profile.Settings
	name, category, phase string
}

func (f *routeFlags) bind(set *flag.FlagSet) {
	set.StringVar(&f.name, "profile", "default", "profile name (overrides the category mapping and disables automatic substitution)")
	set.StringVar(&f.category, "category", "", "task category (exploration, mechanical, implementation, review, research, documentation)")
	set.StringVar(&f.phase, "phase", "", "routing phase (initial, remediation, review)")
	settingsFlags(set, "", &f.invocation)
	settingsFlags(set, "worker-", &f.worker)
}

func (f *routeFlags) request(set *flag.FlagSet) (profile.RouteRequest, error) {
	request := profile.RouteRequest{Category: f.category, Phase: f.phase, Invocation: f.invocation, Worker: f.worker}
	var err error
	set.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "profile":
			request.Profile = &f.name
		case "category":
			if f.category == "" {
				err = errors.New("-category requires a task category")
			}
		case "phase":
			if f.phase == "" {
				err = errors.New("-phase requires a routing phase")
			}
		}
	})
	return request, err
}

type routePreview struct {
	DryRun bool `json:"dry_run"`
	profile.Settings
	Inherited []string       `json:"inherited"`
	Route     routeSelection `json:"route"`
}

type routeSelection struct {
	Plan      profile.RoutePlan    `json:"plan"`
	Selected  string               `json:"selected_profile,omitempty"`
	Source    string               `json:"selection_source"`
	Decisions []runs.RouteDecision `json:"decisions"`
	Remaining int                  `json:"remaining_attempts"`
	Token     string               `json:"preview_token,omitempty"`

	index  int
	budget int
}

func (s routeSelection) preview() routePreview {
	result := routePreview{DryRun: true, Route: s}
	if s.index >= 0 {
		candidate := s.Plan.Candidates[s.index]
		result.Settings, result.Inherited = candidate.Settings, candidate.Inherited
	}
	return result
}

func profilesRoute(args []string) (any, error) {
	set := flags("profiles route")
	var options routeFlags
	options.bind(set)
	tree := set.String("tree", ".", "worker Git worktree")
	if err := parse(set, args); err != nil {
		return nil, err
	}
	request, err := options.request(set)
	if err != nil {
		return nil, err
	}
	worktree, err := gitRoot(*tree)
	if err != nil {
		return nil, err
	}
	repo, err := gitCommon(worktree)
	if err != nil {
		return nil, err
	}
	plan, err := profile.ResolveRoute(context.Background(), routeProject(worktree, repo), worktree, request)
	if err != nil {
		return nil, err
	}
	selection := chooseRoute(plan, routeContinuation{}, "", "", worktree)
	return selection.preview(), nil
}

func routeProject(worktree, repo string) string {
	if manager, err := gitRoot("."); err == nil && manager != worktree {
		if common, err := gitCommon(manager); err == nil && common == repo {
			return manager
		}
	}
	return worktree
}

type routeContinuation struct {
	previous               *runs.Task
	ref                    string
	action                 string
	evidence               runs.RouteEvidence
	unconfirmedBriefs      map[string]bool
	deliveryReconciliation string
	reconciledBriefDigest  string
}

func chooseRoute(plan profile.RoutePlan, next routeContinuation, runID, taskID, worktree string) routeSelection {
	s := routeSelection{Plan: plan, Source: plan.Source, Remaining: plan.Policy.MaxAttempts, budget: plan.Policy.MaxAttempts, index: -1}
	rootID, objective := "", ""
	if runID != "" {
		rootID = runID + "/" + taskID
		objective = rootID
	}
	start, end := 0, len(plan.Candidates)
	policy := plan.Policy
	var baseline *profile.Candidate
	var previous *runs.RouteRecord
	if next.previous != nil {
		objective = next.previous.Objective
		previous = next.previous.Route
	}
	if previous != nil {
		rootID = previous.ID
		s.budget = previous.AttemptBudget
		if plan.BudgetConfigured && next.action != "retry" && next.action != "fallback" {
			s.budget = min(s.budget, plan.Policy.MaxAttempts)
		}
		s.Remaining = max(0, s.budget-previous.AttemptsUsed)
		switch next.action {
		case "retry", "fallback":
			policy = previous.Policy
			start = previous.CandidateIndex
			if next.action == "retry" {
				end = start + 1
			} else {
				start++
			}
			s.Source = "policy_fallback"
		case "escalate":
			s.Source = "policy_escalation"
		}
	}
	add := func(candidate *profile.Candidate, action, reason string, evidence runs.RouteEvidence) {
		decision := runs.RouteDecision{
			Version: runs.RouteVersion, RouteID: rootID, Objective: objective, Task: taskID,
			Predecessor: next.ref, Category: plan.Category, Phase: plan.Phase, Action: action,
			Reason: reason, Evidence: evidence, Remaining: max(s.Remaining, 0),
		}
		if candidate != nil {
			decision.Candidate, decision.Profile = candidate.Name, candidate
		}
		s.Decisions = append(s.Decisions, decision)
	}
	switch {
	case s.Remaining <= 0:
		add(nil, "stop", "attempt_budget_exhausted", next.evidence)
		return s
	case next.action == "stop":
		add(nil, "stop", "intervention_required", next.evidence)
		return s
	case (next.action == "retry" || next.action == "fallback") && !slices.Equal(plan.Policy.Profiles, previous.CandidateOrder):
		add(nil, "stop", "candidate_order_changed", next.evidence)
		return s
	}
	for i := start; i < end; i++ {
		candidate := &plan.Candidates[i]
		var blocked string
		switch {
		case next.action == "retry" || next.action == "fallback":
			blocked = candidate.TransitionBlock(previous.Settings, previous.AccountBinding)
			if next.evidence.Outcome == runs.RateLimitReached && candidate.Binding() != next.evidence.AccountBinding {
				blocked = "rate_limit_scope_changed"
			}
		case next.action == "escalate":
			blocked = candidate.PhaseBlock(previous.Settings, previous.AccountBinding)
		case previous != nil && !plan.Explicit:
			blocked = candidate.PhaseBlock(previous.Settings, previous.AccountBinding)
		}
		if blocked == "" && baseline != nil {
			blocked = candidate.TransitionBlock(baseline.Settings, baseline.Binding())
		}
		if next.evidence.DeliveryUncertain && !plan.Explicit &&
			(candidate.Status == "unavailable" || (previous != nil && candidate.Name != previous.SelectedProfile)) {
			add(candidate, "stop", string(runs.UnconfirmedDelivery), next.evidence)
			return s
		}
		if blocked != "" {
			add(candidate, "stop", blocked, runs.RouteEvidence{Outcome: runs.AuthPermissionRequired})
			return s
		}
		switch candidate.Status {
		case "eligible":
			s.index, s.Selected = i, candidate.Name
			add(candidate, "select", s.Source, next.evidence)
			s.Token = routeToken(s, next, worktree)
			return s
		case "unavailable":
			evidence := runs.RouteEvidence{Outcome: runs.HarnessUnavailable, Confirmed: true, Preflight: true}
			legacyReplacement := next.previous != nil && previous == nil
			if !legacyReplacement && next.action != "retry" &&
				runs.RouteTransition(policy, plan.Explicit, s.Remaining, evidence, time.Time{}) == "fallback" {
				add(candidate, "skip", candidate.Reason, evidence)
				baseline = candidate
				if next.action != "escalate" {
					s.Source = "policy_fallback"
				}
				continue
			}
			add(candidate, "stop", candidate.Reason, evidence)
			return s
		default:
			outcome := runs.VerificationFailure
			if candidate.Reason == "permission_or_account_regression" {
				outcome = runs.AuthPermissionRequired
			}
			add(candidate, "stop", candidate.Reason, runs.RouteEvidence{Outcome: outcome, Preflight: true})
			return s
		}
	}
	add(nil, "stop", "no_eligible_candidate", next.evidence)
	return s
}

func sameRoutePlan(first, second profile.RoutePlan) bool {
	before, _ := json.Marshal(first.Policy)
	after, _ := json.Marshal(second.Policy)
	return string(before) == string(after) && first.Category == second.Category && first.Phase == second.Phase &&
		slices.EqualFunc(first.Candidates, second.Candidates, func(a, b profile.Candidate) bool {
			return a.PreviewToken() == b.PreviewToken()
		})
}

func routeToken(selection routeSelection, next routeContinuation, worktree string) string {
	h := sha256.New()
	h.Write([]byte(worktree))
	policy, _ := json.Marshal(selection.Plan.Policy)
	evidence, _ := json.Marshal(next.evidence)
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%s\x00%s",
		selection.Plan.Category, selection.Plan.Phase, selection.Source, selection.Remaining,
		policy, next.ref, next.action, evidence)
	if next.previous != nil && next.previous.Route != nil {
		fmt.Fprintf(h, "\x00%s\x00%s", next.previous.Route.LaunchClaimID, next.previous.UpdatedAt)
	}
	if next.deliveryReconciliation != "" {
		fmt.Fprintf(h, "\x00%s\x00%s", next.deliveryReconciliation, next.reconciledBriefDigest)
	}
	for _, candidate := range selection.Plan.Candidates {
		fmt.Fprintf(h, "\x00%s", candidate.PreviewToken())
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

var routeEvidenceID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/#-]{0,255}$`)

func routeReplacementTask(run *runs.Run, ref string) (*runs.Run, *runs.Task, error) {
	runID, taskID, qualified := strings.Cut(ref, "/")
	if !qualified {
		runID, taskID = run.ID, ref
	}
	source := run
	if runID != run.ID {
		var err error
		source, err = runs.Load(runID)
		if err != nil {
			return nil, nil, err
		}
		if source.Repo != run.Repo {
			return nil, nil, errors.New("routed predecessor belongs to a different repository")
		}
	}
	task := source.Tasks[taskID]
	if task == nil {
		return nil, nil, fmt.Errorf("unknown replacement task %q in run %q", taskID, runID)
	}
	return source, task, nil
}

func routeUnconfirmedBriefs(run *runs.Run, task *runs.Task) (map[string]bool, error) {
	digests := make(map[string]bool)
	for {
		record, _ := recordedTerminal(task)
		if routeDeliveryUncertain(task, record) {
			digest := task.InstructionDigest()
			if digest == "" {
				return nil, errors.New("cannot identify unconfirmed delivery instruction")
			}
			digests[digest] = true
		}
		if task.Route.UnconfirmedBriefDigests != nil || task.Replaces == "" {
			maps.Copy(digests, task.Route.UnconfirmedBriefDigests)
			return digests, nil
		}
		// Older ledgers have no set, so recover unresolved sends from their predecessors.
		source, previous, err := routeReplacementTask(run, task.Replaces)
		if err != nil {
			return nil, err
		}
		if previous.Route == nil || previous.Route.ID != task.Route.ID ||
			previous.Route.AttemptsUsed >= task.Route.AttemptsUsed {
			return nil, errors.New("cannot verify unresolved delivery in the predecessor route")
		}
		run, task = source, previous
	}
}

func (c cli) routePredecessor(run *runs.Run, ref, cause, because, cooldown, reconciliation string, request *profile.RouteRequest, reviews, brief string) (routeContinuation, error) {
	if ref == "" {
		if attributionCause(cause) && routeEvidenceID.MatchString(because) {
			cause, because = "", ""
		}
		if cause == "review_escalation" && reviews != "" && routeEvidenceID.MatchString(because) &&
			(request.Phase == "" || request.Phase == "review") && cooldown == "" && reconciliation == "" {
			return routeContinuation{}, nil
		}
		if cause != "" || because != "" || cooldown != "" || reconciliation != "" ||
			(request.Phase != "" && request.Phase != profile.InitialPhase) {
			return routeContinuation{}, errors.New("a phase transition, routing outcome, or delivery reconciliation requires -replaces")
		}
		return routeContinuation{}, nil
	}
	source, previous, err := routeReplacementTask(run, ref)
	if err != nil {
		return routeContinuation{}, err
	}
	next := routeContinuation{previous: previous, ref: source.ID + "/" + previous.ID}
	explicitPhase := request.Phase != ""
	prior := previous.Route
	if prior != nil && prior.Version != runs.RouteVersion {
		return routeContinuation{}, errors.New("unsupported predecessor route version")
	}
	record, recordErr := recordedTerminal(previous)
	next.evidence.DeliveryUncertain = routeDeliveryUncertain(previous, record)
	if prior != nil {
		next.unconfirmedBriefs, err = routeUnconfirmedBriefs(source, previous)
		if err != nil {
			return routeContinuation{}, err
		}
		request.RequireRoutedTrust = true
		if request.Category == "" {
			request.Category = prior.Category
		}
		if request.Phase == "" {
			request.Phase = prior.Phase
		}
	}
	digest := runs.InstructionDigest(brief)
	if reconciliation != "" {
		if !routeEvidenceID.MatchString(reconciliation) || !next.unconfirmedBriefs[digest] {
			return routeContinuation{}, errors.New("-reconcile-delivery requires an evidence reference for an unresolved original instruction")
		}
		delete(next.unconfirmedBriefs, digest)
		next.deliveryReconciliation = reconciliation
		next.reconciledBriefDigest = digest
		if digest == previous.InstructionDigest() {
			next.evidence.DeliveryUncertain = false
		}
	}
	next.evidence.DeliveryUncertain = next.evidence.DeliveryUncertain || next.unconfirmedBriefs[digest]
	if attributionCause(cause) && routeEvidenceID.MatchString(because) {
		cause, because = "", ""
	}
	if cause == "" {
		if because != "" || cooldown != "" || (prior != nil && (request.Phase != prior.Phase || request.Category != prior.Category)) ||
			(prior == nil && request.Phase != "" && request.Phase != profile.InitialPhase) {
			return routeContinuation{}, errors.New("changing route phase or category requires -cause and -because")
		}
		return next, nil
	}
	if prior == nil {
		return routeContinuation{}, errors.New("saved predecessor has no route policy")
	}
	outcome := runs.RouteOutcome(cause)
	review := cause == "review_escalation"
	if !review && !runs.ValidRouteOutcome(outcome) {
		return routeContinuation{}, errors.New("unknown routing outcome")
	}
	if !routeEvidenceID.MatchString(because) {
		return routeContinuation{}, errors.New("-cause requires -because with a recorded evidence reference")
	}
	if cooldown != "" && outcome != runs.RateLimitReached {
		return routeContinuation{}, errors.New("-cooldown-until requires -cause rate_limit_reached")
	}
	evidence := runs.RouteEvidence{Outcome: outcome, Reference: because, Confirmed: true, ManagerConfirmed: true,
		ReviewEscalation: review, DeliveryUncertain: next.evidence.DeliveryUncertain}
	if review {
		evidence.Outcome = ""
	}
	launchEvidence := c.routeLaunchEvidence(previous)
	switch outcome {
	case runs.StartupFailure:
		evidence = launchEvidence
		evidence.Reference = because
		evidence.DeliveryUncertain = next.evidence.DeliveryUncertain
	case runs.RateLimitReached:
		evidence.Stopped = launchEvidence.Stopped || (recordErr == nil && c.routeWorkerStopped(record))
		evidence.Reconciled = evidence.Stopped && (launchEvidence.BeforeDelivery ||
			(record.Dispatch == submitted && record.Turn == finished && !previous.Attempts[previous.Attempt].Evidence.Timing.Delivered.At.IsZero()))
		if cooldown != "" {
			var err error
			evidence.CooldownUntil, err = time.Parse(time.RFC3339, cooldown)
			if err != nil {
				return routeContinuation{}, errors.New("-cooldown-until requires an RFC3339 timestamp")
			}
			evidence.QuotaScopeVerified, evidence.AccountBinding = true, prior.AccountBinding
		}
	}
	phaseTransition := outcome == runs.ConfirmedDefect || review
	if (phaseTransition || (outcome == runs.RateLimitReached && record.Dispatch == submitted)) && !evidence.DeliveryUncertain {
		digest := runs.InstructionDigest(brief)
		repeated := false
		if saved := previous.InstructionDigest(); saved != "" {
			repeated = saved == digest
		} else {
			earlier, err := attemptBrief(previous, previous.Attempt)
			if err != nil {
				return routeContinuation{}, errors.New("cannot verify the predecessor brief")
			}
			var prefix string
			if len(previous.Config) == 0 {
				prefix = prepareBrief(prior.Settings, "")
			} else {
				prefix, err = prepareRecordedBrief(previous, "")
				if err != nil {
					return routeContinuation{}, err
				}
			}
			repeated = sameRecordedInstruction(earlier, prefix, prefix+brief, digest)
		}
		if repeated {
			return routeContinuation{}, errors.New("this transition requires a new bounded brief")
		}
	}
	next.evidence = evidence
	next.action = runs.RouteTransition(prior.Policy, prior.ExplicitProfile || request.Profile != nil,
		prior.AttemptBudget-prior.AttemptsUsed, evidence, time.Now())
	if next.action == "escalate" {
		want := "remediation"
		if review {
			want = "review"
			if reviews == "" {
				return routeContinuation{}, errors.New("review escalation requires -reviews")
			}
		}
		if !explicitPhase || request.Phase != want {
			return routeContinuation{}, fmt.Errorf("manager escalation requires explicit -phase %s", want)
		}
		category, phase := prior.Policy.EscalationDestination(prior.Category, want)
		if request.Category != prior.Category && request.Category != category {
			return routeContinuation{}, errors.New("category does not match the recorded escalation target")
		}
		request.Category, request.Phase = category, phase
	} else if request.Phase != prior.Phase || request.Category != prior.Category {
		if !phaseTransition || next.action != "stop" {
			return routeContinuation{}, errors.New("only an authorized escalation may change category or phase")
		}
	}
	return next, nil
}

const routeProcessExitUnverified = "recorded worker process exit could not be verified"

func (c cli) verifyRoutedExit(task *runs.Task, record terminalRecord, observed transport.Terminal, err error) error {
	if err != nil || task == nil || task.Route == nil || observed.Status != "exited" {
		return err
	}
	record.Terminal = observed
	if !c.routeWorkerStopped(record) {
		return fmt.Errorf("%w: %s", transport.ErrIdentity, routeProcessExitUnverified)
	}
	return nil
}

func (c cli) verifyRoutedExitContext(ctx context.Context, task *runs.Task, record terminalRecord, observed transport.Terminal, err error) error {
	if err != nil || task == nil || task.Route == nil || observed.Status != "exited" {
		return err
	}
	record.Terminal = observed
	stopped, goneErr := c.routeWorkerStoppedContext(ctx, record)
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(goneErr, context.Canceled) || errors.Is(goneErr, context.DeadlineExceeded) {
		return goneErr
	}
	if !stopped {
		return fmt.Errorf("%w: %s", transport.ErrIdentity, routeProcessExitUnverified)
	}
	return nil
}

// checkRoutedExits guards terminal observations for routed workers.
func (c cli) checkRoutedExits(runID string) cli {
	adapter := c.terminal
	verify := func(observed transport.Terminal, err error) (transport.Terminal, error) {
		if err != nil || observed.Status != "exited" {
			return observed, err
		}
		run, err := runs.Load(runID)
		if err != nil {
			return observed, err
		}
		for _, task := range run.Tasks {
			if task.Route == nil {
				continue
			}
			record, err := recordedTerminal(task)
			if err != nil || !sameTerminal(record.Terminal, observed) {
				continue
			}
			if err := c.verifyRoutedExit(task, record, observed, nil); err != nil {
				return observed, err
			}
		}
		return observed, nil
	}
	c.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		return verify(adapter.inspect(terminal, pending))
	}
	return c
}

func (c cli) routeWorkerStopped(record terminalRecord) bool {
	// The terminal's exited status can reflect an ended agent row even while
	// the terminal is running. Require independent proof for a routed worker.
	if record.Status != "exited" || record.ID == "" || record.PID <= 0 ||
		record.StartTime == "" || c.terminal.processGone == nil {
		return false
	}
	gone, err := c.terminal.processGone(record.ProcessIdentity)
	return gone && err == nil
}

func (c cli) routeWorkerStoppedContext(ctx context.Context, record terminalRecord) (bool, error) {
	if record.Status != "exited" || record.ID == "" || record.PID <= 0 || record.StartTime == "" {
		return false, nil
	}
	if c.terminal.processGoneContext != nil {
		return c.terminal.processGoneContext(ctx, record.ProcessIdentity)
	}
	if c.terminal.processGone != nil {
		return c.terminal.processGone(record.ProcessIdentity)
	}
	return false, nil
}

func routeDeliveryUncertain(task *runs.Task, record terminalRecord) bool {
	timing := task.Attempts[task.Attempt].Evidence.Timing
	return record.Dispatch == sending || (record.Dispatch != pending && record.Dispatch != submitted &&
		!timing.DispatchAt.IsZero() && timing.Delivered.At.IsZero())
}

func (c cli) routeLaunchEvidence(task *runs.Task) runs.RouteEvidence {
	record, err := recordedTerminal(task)
	evidence := runs.RouteEvidence{Reference: task.Route.LaunchClaimID}
	entry := task.Attempts[task.Attempt]
	switch {
	case routeDeliveryUncertain(task, record):
		evidence.DeliveryUncertain = true
	case err != nil || task.State == "uncertain" || task.State == "stale":
		evidence.ExecutionUncertain = true
	case record.Status == "exited":
		evidence.Outcome = runs.StartupFailure
		evidence.Stopped = c.routeWorkerStopped(record)
		evidence.Confirmed = evidence.Stopped
		evidence.BeforeDelivery = record.Turn == notStarted && (record.Dispatch == stopped || record.Dispatch == pending) &&
			entry.Evidence.Timing.DispatchAt.IsZero() && entry.Response == nil
	case record.Status == "blocked":
		switch record.Kind {
		case "startup/trust", "startup/hooks", "startup/auth", "startup/login", "permission", "auth":
			evidence.Outcome, evidence.Confirmed = runs.AuthPermissionRequired, true
		default:
			evidence.ExecutionUncertain = true
		}
	}
	return evidence
}

func routeAdmission(selection routeSelection, next routeContinuation, runID, taskID, brief string) *runs.RouteAdmission {
	plan := selection.Plan
	if next.previous != nil && next.previous.Route == nil {
		return nil
	}
	if !plan.Routed && next.previous == nil {
		return nil
	}
	candidate := plan.Candidates[selection.index]
	record := runs.RouteRecord{
		Version: runs.RouteVersion, ID: runID + "/" + taskID, Category: plan.Category,
		Phase: plan.Phase, Policy: plan.Policy, CandidateOrder: plan.Policy.Profiles,
		CandidateIndex: selection.index, SelectedProfile: candidate.Name, SelectionSource: selection.Source,
		ExplicitProfile: plan.Explicit, Settings: candidate.Settings, Sources: candidate.Sources,
		AttemptBudget: selection.budget, AccountBinding: candidate.Binding(), BriefDigest: runs.InstructionDigest(brief),
		UnconfirmedBriefDigests: next.unconfirmedBriefs, DeliveryReconciliation: next.deliveryReconciliation,
	}
	for _, decision := range selection.Decisions {
		if decision.Action == "skip" {
			record.PreflightSkips = append(record.PreflightSkips, decision.Candidate)
		}
	}
	if next.previous != nil {
		prior := next.previous.Route
		record.ID = prior.ID
		if next.action == "retry" || next.action == "fallback" {
			record.Policy = prior.Policy
		}
	}
	record.Cause = string(runs.ClassifyRouteOutcome(next.evidence))
	if next.evidence.ReviewEscalation && record.Cause == "" {
		record.Cause = "review_escalation"
	}
	record.EvidenceRef = next.evidence.Reference
	return &runs.RouteAdmission{Record: record, Decisions: selection.Decisions,
		Previous: next.previous, Action: next.action, Evidence: next.evidence}
}

func routeStop(runID string, selection routeSelection, dryRun, routed bool) (any, error) {
	last := selection.Decisions[len(selection.Decisions)-1]
	if !routed && last.Profile != nil {
		if err := last.Profile.PreflightError(); err != nil {
			return nil, err
		}
	}
	if !dryRun && routed {
		if err := runs.LogRouteDecisions(runID, selection.Decisions); err != nil {
			return nil, err
		}
	}
	preview := selection.preview()
	preview.DryRun = dryRun
	return nil, resultError{error: fmt.Errorf("routing stopped: %s", last.Reason), value: preview, code: attentionExit}
}

func (c cli) recordRouteOutcome(runID string, task *runs.Task, evidence runs.RouteEvidence, action, reason string) (*runs.Task, error) {
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		current := run.Tasks[task.ID]
		if current == nil || !sameObservationSnapshot(current, task) ||
			current.Route == nil || current.Route.LaunchClaimID != task.Route.LaunchClaimID {
			return errors.New("worker changed while recording routing evidence")
		}
		run.AddRouteOutcome(current, evidence, action, reason)
		run.ObserveReviewerLaunch(current, evidence.Confirmed && evidence.BeforeDelivery && evidence.Outcome == runs.StartupFailure)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[task.ID], nil
}

// launchClaimedWorker holds the run lock from the final claim check through
// publication of the observed terminal. On interruption the already committed
// claim stays in run.json for resume to reconcile by the deterministic name.
func (c cli) launchClaimedWorker(runID, taskID, pane, cwd string, dir *os.File, candidate profile.Candidate, argv []string) (*runs.Task, error) {
	run, err := runs.Update(runID, func(run *runs.Run) error {
		task := run.Tasks[taskID]
		if task == nil || task.Route == nil || task.Route.LaunchClaimID != runID+"/"+taskID ||
			task.State != "reserved" || len(task.Terminal) != 0 {
			return errors.New("routing launch claim changed. Use resume to reconcile the worker")
		}
		if err := task.VerifyWorkerDirectory(dir); err != nil {
			task.State, task.Blocker = "failed", "worktree verification failed before launch"
			run.AddRouteOutcome(task, runs.RouteEvidence{Outcome: runs.VerificationFailure, Confirmed: true}, "stop", "worktree_changed")
			return nil
		}
		if err := candidate.VerifyBinding(); err != nil {
			task.State, task.Blocker = "failed", "account binding changed before launch"
			run.AddRouteOutcome(task, runs.RouteEvidence{Outcome: runs.AuthPermissionRequired, Confirmed: true}, "stop", "account_binding_changed")
			return nil
		}
		settings := candidate.Settings
		terminal, launchErr := c.terminal.start(workerName(runID, taskID), pane, settings.Placement, cwd, settings.Harness, argv)
		record := terminalRecord{Terminal: terminal, Dispatch: pending, Turn: notStarted}
		if terminal.ID != "" && c.terminal.process != nil {
			record.ProcessIdentity = c.terminal.process(terminal.ID)
		}
		if terminal.ID != "" && terminal.Status == "exited" && !c.routeWorkerStopped(record) {
			record.Status = "unknown"
			task.State, task.Blocker = "uncertain", routeProcessExitUnverified+". Run resume to reconcile the worker"
			return storeTerminal(task, record)
		}
		switch {
		case launchErr != nil || terminal.ID == "":
			task.State, task.Blocker = "uncertain", "launch could not be verified. Run resume to reconcile the worker"
		default:
			applyObservation(task, &record, nil)
			run.ObserveReviewerLaunch(task, record.Status == "exited" && record.Dispatch == stopped)
		}
		if terminal.ID != "" {
			return storeTerminal(task, record)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[taskID], nil
}

// A readable task ID stays bounded even when the manager supplied a long ID.
func routeSuccessorID(root, predecessor string, attempt int) string {
	sum := sha256.Sum256([]byte(predecessor))
	return fmt.Sprintf("%.100s-r%d-%x", root, attempt, sum[:4])
}
