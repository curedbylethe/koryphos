package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/curedbylethe/koryphos/internal/profile"
	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

var paneID = regexp.MustCompile(`^pane_[[:alnum:]_-]+$`)

func workerName(runID, taskID string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + taskID))
	slug := strings.ToLower(strings.ReplaceAll(taskID, ".", "-"))
	return fmt.Sprintf("kp-%.16s-%x", slug, sum[:5])
}

func resolvePane(pane string) (string, error) {
	if pane == "current" {
		pane = os.Getenv("CMUX_PANE_ID")
		if pane == "" {
			return "current", nil
		}
	}
	if !paneID.MatchString(pane) {
		return "", errors.New("pass -pane pane_ID or set CMUX_PANE_ID for -pane current")
	}
	return pane, nil
}

func (c cli) worker(action, runID, taskID string, args []string) (any, error) {
	if action == "start" {
		return c.start(runID, taskID, args)
	}
	set := flags("worker " + action)
	switch action {
	case "send":
		next := set.Int("next", 0, "next attempt number for a new instruction")
		file := set.String("brief", "", "brief file")
		overBudget := set.String("over-budget", "", "reason for an extra review round")
		var attribution runs.AttemptAttribution
		bindAttemptAttribution(set, &attribution)
		if err := parse(set, args); err != nil {
			return nil, err
		}
		if *next == 0 && set.NFlag() != 0 {
			var needsNext bool
			set.Visit(func(f *flag.Flag) {
				switch f.Name {
				case "review-scope", "candidate", "cause", "because":
					needsNext = true
				}
			})
			if *overBudget != "" {
				return nil, errors.New("-over-budget requires -next")
			}
			if needsNext {
				return nil, errors.New("review attribution flags require -next")
			}
		}
		brief, err := readInput("brief", *file)
		if err != nil {
			return nil, err
		}
		task, err := loadTask(runID, taskID)
		if err != nil {
			return nil, err
		}
		if *next != 0 {
			if err := validateAttemptAttribution(set, attribution, task.Reviews != "", true); err != nil {
				return nil, err
			}
			task, err = c.followUp(runID, task, *next, brief, *overBudget, attribution)
			if err != nil {
				return nil, err
			}
			return c.dispatchReservedBrief(runID, task)
		}
		if task.Attempt == 1 && task.Session != nil && task.Session.Mode == runs.SessionResumed {
			if task.Session.BriefDigests[1] != runs.InstructionDigest(brief) {
				return nil, errors.New("brief differs from the reserved brief")
			}
			return c.dispatchSessionBrief(runID, task, brief)
		}
		digest := task.InstructionDigest()
		if task.Session != nil && task.Session.Mode == runs.SessionFallbackFresh && task.Session.BriefDigests[task.Attempt] != "" {
			digest = task.Session.BriefDigests[task.Attempt]
		}
		if digest != "" {
			if digest != runs.InstructionDigest(brief) {
				return nil, errors.New("brief differs from the reserved brief")
			}
			if (task.Route != nil && task.Route.ReservedBriefDigest != "") || task.Session != nil {
				return c.dispatchReservedBrief(runID, task)
			}
		}
		if task.Route != nil && task.Attempt == 1 && task.Handoff != nil && task.Handoff.Route != nil {
			return nil, errors.New("cannot verify the legacy routing handoff in the reserved brief. Use worker retire and start a replacement")
		}
		prepared, err := prepareRecordedBrief(task, brief)
		if err != nil {
			return nil, err
		}
		return c.dispatch(runID, task, prepared)
	case "wait":
		timeout := set.Duration("timeout", 30*time.Second, "maximum wait")
		if err := parse(set, args); err != nil {
			return nil, err
		}
		if *timeout <= 0 {
			return nil, errors.New("wait timeout must be positive")
		}
		return c.wait(runID, taskID, *timeout)
	case "inspect":
		if err := parse(set, args); err != nil {
			return nil, err
		}
		return c.inspect(runID, taskID)
	case "result":
		return c.workerResult(runID, taskID, args)
	case "report":
		file := set.String("file", "", "report file")
		revision := set.String("revision", "", "clean candidate Git revision")
		confirmStopped := set.Bool("confirm-stopped", false, "verify terminal exit before reporting")
		if err := parse(set, args); err != nil {
			return nil, err
		}
		var report string
		var fileProvided, revisionProvided bool
		set.Visit(func(f *flag.Flag) {
			if f.Name == "file" {
				fileProvided = true
			}
			if f.Name == "revision" {
				revisionProvided = true
			}
		})
		if fileProvided {
			var err error
			report, err = readInput("file", *file)
			if err != nil {
				return nil, err
			}
		}
		if revisionProvided && *revision == "" {
			return nil, errors.New("-revision requires a full Git SHA")
		}
		return c.report(runID, taskID, report, *confirmStopped, *revision)
	case "retire":
		reason := set.String("reason", "", "reason for retiring the worker")
		confirmStopped := set.Bool("confirm-stopped", false, "confirm the worker stopped when no identity can be verified")
		if err := parse(set, args); err != nil {
			return nil, err
		}
		return c.retire(runID, taskID, *reason, *confirmStopped)
	case "review":
		return reviewDisposition(runID, taskID, args)
	default:
		return nil, fmt.Errorf("unknown worker command %q", action)
	}
}

func (c cli) followUp(runID string, task *runs.Task, next int, instruction, overBudget string, attribution ...runs.AttemptAttribution) (*runs.Task, error) {
	if task.Attempt+1 != next || (task.State != "active" && task.State != "blocked" && task.State != "uncertain") {
		return nil, errors.New("expected next attempt on a live task")
	}
	prefix, err := prepareRecordedBrief(task, "")
	if err != nil {
		return nil, err
	}
	brief := prefix + instruction
	digest := runs.InstructionDigest(instruction)
	for attempt := 1; attempt <= task.Attempt; attempt++ {
		savedDigest := task.InstructionDigestForAttempt(attempt)
		if task.Session != nil && task.Session.BriefDigests[attempt] != "" {
			savedDigest = task.Session.BriefDigests[attempt]
		}
		repeated := savedDigest == digest
		if !repeated && (attempt == task.Attempt || task.Attempts[attempt].Brief != "") {
			earlier, err := attemptBrief(task, attempt)
			if err != nil {
				return nil, fmt.Errorf("cannot rule out a repeated brief: %w. Use worker retire and start a replacement", err)
			}
			if savedDigest == "" {
				repeated = sameRecordedInstruction(earlier, prefix, brief, digest)
			} else {
				repeated = earlier == strings.TrimSpace(brief)
			}
		}
		if repeated {
			return nil, fmt.Errorf("brief is identical to the brief of attempt %d. Use worker wait to check that attempt, or say in the new brief why the work continues", attempt)
		}
	}
	record, err := recordedTerminal(task)
	if err != nil || record.Dispatch != submitted {
		if task.State == "uncertain" || task.State == "blocked" {
			return taskResult(task, nil, attentionExit)
		}
		if err != nil {
			return nil, err
		}
		return nil, errors.New("verify the previous submission before a follow-up")
	}
	observed, inspectErr := c.observe(record)
	currentRecord, accepted := observeSample(task, record, observed, inspectErr)
	if !accepted || inspectErr != nil || currentRecord.Status != "idle" || !turnOver(currentRecord.Turn) {
		saved, err := c.recordObservation(runID, task, record, observed, inspectErr, "")
		if err != nil {
			return nil, err
		}
		if saved.State == "blocked" || saved.State == "failed" || saved.State == "uncertain" {
			return taskResult(saved, nil, attentionExit)
		}
		return nil, errors.New("a follow-up requires an idle worker whose previous turn is over")
	}
	revision := runs.ProbeTaskRevision(runID, task)
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		current := run.Tasks[task.ID]
		if current == nil || !sameSnapshot(current, task) || current.Tree != task.Tree || current.Branch != task.Branch {
			return errors.New("worker changed while verifying follow-up eligibility")
		}
		if err := validateTaskEffortBounds(current); err != nil {
			return err
		}
		observeWorkerCompletion(current, currentRecord)
		history := current.Attempts[current.Attempt]
		history.Evidence.Outcome, history.Evidence.Blockers = workerOutcome(current, currentRecord)
		current.SaveAttempt(current.Attempt, history)
		if err := run.CheckSessionBrief(current, digest); err != nil {
			return err
		}
		if err := run.FollowUp(current, brief, overBudget, attribution...); err != nil {
			return err
		}
		current.SaveInstructionDigest(digest)
		current.SaveSessionInstructionDigest(digest)
		entry := current.Attempts[current.Attempt]
		entry.Evidence.ReservedRevision = revision
		current.SaveAttempt(current.Attempt, entry)
		currentRecord.Dispatch, currentRecord.Turn = pending, notStarted
		currentRecord.DeliveryUncertain = false
		currentRecord.BaselineState, currentRecord.BaselineSequence = "", ""
		applyObservation(current, &currentRecord, nil)
		return storeTerminal(current, currentRecord)
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[task.ID], nil
}

func (c cli) report(runID, taskID, report string, confirmStopped bool, revision ...string) (*runs.Task, error) {
	previous, err := loadTask(runID, taskID)
	if err != nil {
		return nil, err
	}
	record, checkErr := c.reportTerminal(previous, confirmStopped)
	if checkErr != nil {
		// A receipt may finish the turn while the terminal is being queried.
		current, err := loadTask(runID, taskID)
		if err != nil {
			return nil, err
		}
		if current.Attempt != previous.Attempt || sameSnapshot(current, previous) ||
			current.Attempts[current.Attempt].Response == nil {
			return nil, sessionDiagnostic(previous, checkErr)
		}
		previous = current
		record, checkErr = c.reportTerminal(previous, confirmStopped)
		if checkErr != nil {
			return nil, sessionDiagnostic(previous, checkErr)
		}
	}
	if report == "" {
		current, err := c.awaitResponse(runID, previous, record)
		if err != nil {
			return nil, err
		}
		if !sameSnapshot(current, previous) {
			record, err = c.reportTerminal(current, confirmStopped)
			if err != nil {
				return nil, err
			}
			previous = current
		}
	}

	checkpoint := runs.ProbeCheckpointRevision(runID, previous)
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		task := run.Tasks[taskID]
		if task == nil || !sameSnapshot(task, previous) {
			return errors.New("worker changed while verifying report eligibility")
		}
		claimSource := "report_file"
		if report == "" {
			claimSource = "stored_response"
			response := task.Attempts[task.Attempt].Response
			if response == nil {
				return missingResponse(task, task.Attempt)
			}
			text, err := run.ResponseText(*response)
			if err != nil {
				return err
			}
			if strings.TrimSpace(text) == "" {
				return errors.New("stored response has no report content")
			}
			report = text
		}
		before, _ := recordedTerminal(task)
		record.DeliveryUncertain = record.DeliveryUncertain || before.DeliveryUncertain
		observeWorkerCompletion(task, record)
		if err := storeTerminal(task, record); err != nil {
			return err
		}
		entry := task.Attempts[task.Attempt]
		if entry.Evidence.Timing.ReportedAt.IsZero() && task.Report == "" {
			entry.Evidence.Timing.ReportedAt = time.Now().UTC()
		}
		task.Checkpoint(checkpoint)
		entry.Evidence.ReportSource = claimSource
		task.SaveAttempt(task.Attempt, entry)
		candidateReport := len(revision) != 0 && revision[0] != ""
		if candidateReport {
			if task.State == "reviewed" && strings.EqualFold(task.Reviewed, revision[0]) {
				return fmt.Errorf("task %q already accepted revision %s", taskID, task.Reviewed)
			}
			if err := run.PublishCandidate(task, revision[0]); err != nil {
				return err
			}
		}
		original := record
		original.Dispatch = before.Dispatch
		run.ObserveReviewerLaunch(task, preDeliveryStartupFailure(original, entry))
		if confirmStopped && task.State == "stale" {
			applyObservation(task, &record, nil)
			task.Report = report
			if candidateReport {
				task.State, task.Blocker, task.StaleFrom, task.StaleReason = "reported", "", "", ""
			}
			return nil
		}
		switch task.State {
		case "active", "blocked", "uncertain", "failed", "reported":
		case "stale", "reviewed":
			if !candidateReport || (task.State == "stale" && task.StaleFrom != "reported" && task.StaleFrom != "reviewed") {
				return fmt.Errorf("cannot report task %q in state %s", taskID, task.State)
			}
		default:
			return fmt.Errorf("cannot report task %q in state %s", taskID, task.State)
		}
		task.Report, task.State, task.Blocker, task.StaleFrom, task.StaleReason = report, "reported", "", "", ""
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[taskID], nil
}

func (c cli) reportTerminal(previous *runs.Task, confirmStopped bool) (terminalRecord, error) {
	record, err := recordedTerminal(previous)
	if err != nil {
		return record, err
	}
	var inspectErr error
	if record.Status != "exited" {
		var observed transport.Terminal
		observed, inspectErr = c.observe(record)
		var accepted bool
		record, accepted = observeSample(previous, record, observed, inspectErr)
		if !accepted {
			return record, errors.New("terminal observation is stale")
		}
	}
	c.verifyPendingSessionExit(previous, &record)
	switch {
	case confirmStopped:
		if inspectErr != nil {
			return record, inspectErr
		}
		if record.Status != "exited" {
			return record, errors.New("recorded terminal has not exited")
		}
		if record.Dispatch == sending {
			record.DeliveryUncertain = true
		}
		if record.Dispatch != submitted { // A late answer to a submitted brief is still welcome.
			record.Dispatch = stopped
		}
	case record.Status == "exited" || errors.Is(inspectErr, transport.ErrTerminalMissing):
		if record.Turn != finished {
			return record, errors.New("terminal closed without a finished turn. Use worker retire, or after a verified exit check the work and report with -confirm-stopped")
		}
	case inspectErr != nil:
		return record, inspectErr
	case record.Dispatch == sending:
		return record, errors.New("brief submission is unconfirmed")
	case record.Dispatch != submitted:
		return record, errors.New("report requires a submitted brief")
	case record.Status != "idle" || !turnOver(record.Turn):
		return record, fmt.Errorf("cannot report task %q while terminal is %s and turn is %s", previous.ID, record.Status, record.Turn)
	}
	return record, nil
}

func (c cli) start(runID, taskID string, args []string) (any, error) {
	set := flags("worker start")
	file := set.String("brief", "", "worker brief file")
	tree := set.String("tree", "", "worker Git worktree")
	var sessionOptions sessionFlags
	sessionOptions.bind(set)
	var routeOptions routeFlags
	routeOptions.bind(set)
	var attribution runs.AttemptAttribution
	bindAttemptAttribution(set, &attribution)
	nonReview := set.Bool("non-review", false, "exclude this objective from review analytics")
	cooldown := set.String("cooldown-until", "", "manager-confirmed cooldown end and unchanged quota scope for rate_limit_reached (RFC3339)")
	reconciliation := set.String("reconcile-delivery", "", "evidence reference confirming the original brief's unresolved delivery has been reconciled")
	token := set.String("route-token", "", "require the same decision as this preview token")
	var deps []string
	afterFlag(set, &deps)
	replaces := set.String("replaces", "", "predecessor task ID or RUN/TASK")
	reviews := set.String("reviews", "", "task ID in this run to review")
	overBudget := set.String("over-budget", "", "reason for an extra review round")
	pane := set.String("pane", "current", "manager pane")
	dryRun := set.Bool("dry-run", false, "validate without launching")
	if err := parse(set, args); err != nil {
		return nil, err
	}
	request, err := routeOptions.request(set)
	if err != nil {
		return nil, err
	}
	if err := validateAttemptAttribution(set, attribution, *reviews != "", false); err != nil {
		return nil, err
	}
	if *nonReview && *reviews != "" {
		return nil, errors.New("-non-review cannot be combined with -reviews")
	}
	if *reviews == "" && *overBudget != "" {
		return nil, errors.New("-over-budget requires -reviews")
	}
	brief, err := readInput("brief", *file)
	if err != nil {
		return nil, err
	}
	session, err := sessionOptions.admission(runID, *replaces, brief)
	if err != nil {
		return nil, err
	}
	if session.Predecessor != "" && (*reviews != "" || request.Category == "review") {
		return nil, runs.SessionReviewIsolation
	}
	if session.Predecessor == runID+"/"+taskID {
		return nil, errors.New("use worker send -next to continue a live task")
	}
	run, err := runs.Load(runID)
	if err != nil {
		return nil, err
	}
	if *tree == "" {
		*tree = "."
	}
	worktree, err := gitRoot(*tree)
	if err != nil {
		return nil, err
	}
	common, err := gitCommon(worktree)
	if err != nil {
		return nil, err
	}
	if common != run.Repo {
		return nil, errors.New("worker tree belongs to a different Git repository")
	}
	next, err := c.routePredecessor(run, *replaces, attribution.Cause, attribution.Because, *cooldown, *reconciliation, &request, *reviews, brief)
	if err != nil {
		return nil, err
	}
	project := routeProject(worktree, common)
	plan, err := profile.ResolveRoute(context.Background(), project, worktree, request)
	if err != nil {
		if session.Predecessor != "" && errors.Is(err, profile.ErrEffortBounds) {
			return nil, fmt.Errorf("%w: %w", runs.SessionSettingsChanged, err)
		}
		return nil, err
	}
	if session.Predecessor != "" && plan.Category == "review" {
		return nil, runs.SessionReviewIsolation
	}
	if session.Predecessor != "" {
		res := &runs.SessionResolution{
			ExplicitProfile:    request.Profile != nil,
			Category:           request.Category,
			Phase:              plan.Phase,
			RequireRoutedTrust: request.RequireRoutedTrust,
			Invocation:         request.Invocation,
			Worker:             request.Worker,
			PlanFingerprint:    routePlanFingerprint(plan),
		}
		if request.Profile != nil {
			res.Profile = *request.Profile
		}
		session.Resolution = res
	}
	selection := chooseRoute(plan, next, runID, taskID, worktree)
	if target := run.Tasks[*reviews]; target != nil {
		for i := range selection.Decisions {
			selection.Decisions[i].Objective = target.Objective
		}
	}
	if selection.index < 0 {
		return routeStop(runID, selection, *dryRun, plan.Routed || (next.previous != nil && next.previous.Route != nil))
	}
	if *token != "" && *token != selection.Token {
		return nil, errors.New("route decision changed. Refresh the routing preview before launching")
	}
	reservation := runs.Reservation{
		ID: taskID, Tree: worktree, Brief: brief, Deps: deps, Replaces: *replaces,
		Reviews: *reviews, OverBudget: *overBudget, Session: session,
		Attribution: attribution, NonReview: *nonReview,
	}
	if err := c.resolveSessionLock(run, &reservation, selection); err != nil {
		return nil, err
	}
	if *dryRun {
		return c.previewSession(run, reservation, selection)
	}
	if task := run.Tasks[taskID]; task != nil && task.Route != nil {
		return nil, fmt.Errorf("task %q already has a launch claim. Use resume to reconcile its worker", taskID)
	}
	dir, cwd, err := runs.PinWorkerDirectory(worktree)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	targetPane, err := resolvePane(*pane)
	if err != nil {
		return nil, err
	}
	if *reviews == "" && session.Predecessor == "" {
		if _, err := refreshGit(runID); err != nil {
			return nil, err
		}
	}
	for {
		task, startErr := c.startCandidate(runID, reservation, selection, next, targetPane, cwd, dir)
		if session.Predecessor != "" {
			return c.finishSessionStart(runID, reservation, selection, next, targetPane, task, startErr, func() (profile.RoutePlan, error) {
				return profile.ResolveRoute(context.Background(), routeProject(worktree, common), worktree, request)
			})
		}
		if task == nil || task.Route == nil || startErr == nil {
			return task, startErr
		}
		if task.State == "failed" && len(task.Terminal) == 0 {
			return task, startErr // The launch guard already stopped this route.
		}
		evidence := c.routeLaunchEvidence(task)
		outcome := runs.ClassifyRouteOutcome(evidence)
		if outcome == "" {
			return task, startErr
		}
		remaining := task.Route.AttemptBudget - task.Route.AttemptsUsed
		action := runs.RouteTransition(task.Route.Policy, task.Route.ExplicitProfile, remaining, evidence, time.Now())
		reason := string(outcome)
		if action != "stop" && (next.evidence.DeliveryUncertain || task.Route.UnconfirmedBriefDigests[task.InstructionDigest()]) {
			action, reason = "stop", string(runs.UnconfirmedDelivery)
		}
		if remaining <= 0 && outcome == runs.StartupFailure {
			reason = "attempt_budget_exhausted"
		}
		saved, err := c.recordRouteOutcome(runID, task, evidence, action, reason)
		if err != nil {
			return nil, err
		}
		if action == "stop" {
			var result resultError
			if errors.As(startErr, &result) && result.code == deadlineExit {
				return taskResult(saved, nil, deadlineExit)
			}
			return taskResult(saved, nil, attentionExit)
		}
		next = routeContinuation{previous: saved, ref: runID + "/" + task.ID, action: action, evidence: evidence}
		reservation.ID = routeSuccessorID(taskID, next.ref, saved.Route.AttemptsUsed+1)
		reservation.Replaces = next.ref
		reservation.Attribution.Cause, reservation.Attribution.Because = "", ""
		request.RequireRoutedTrust = true
		rechecked, err := profile.ResolveRoute(context.Background(), project, worktree, request)
		if err != nil {
			return nil, err
		}
		if *token != "" && !sameRoutePlan(plan, rechecked) {
			return nil, errors.New("route plan changed during fallback. Refresh the routing preview before continuing")
		}
		plan = rechecked
		selection = chooseRoute(plan, next, runID, reservation.ID, worktree)
		if selection.index < 0 {
			return routeStop(runID, selection, false, true)
		}
	}
}

func (c cli) startCandidate(runID string, request runs.Reservation, selection routeSelection, next routeContinuation, pane, cwd string, dir *os.File) (*runs.Task, error) {
	candidate := selection.Plan.Candidates[selection.index]
	settings := candidate.Settings
	var receiver []string
	if settings.Harness == "codex" || settings.Harness == "claude" {
		var err error
		receiver, err = turnReceiver(runID, request.ID)
		if err != nil {
			return nil, err
		}
	}
	argv, err := candidate.WorkerCommand(request.Tree, receiver...)
	if err != nil {
		return nil, err
	}
	if settings.Harness == "antigravity" && !selection.Plan.Routed {
		check := candidate.CheckLiveModel(context.Background(), cwd)
		if check.Status != "ok" {
			return nil, errors.New(check.Detail)
		}
	}
	config, err := json.Marshal(sanitizeStoredSettings(settings, selection.Plan.AccountHomes()))
	if err != nil {
		return nil, err
	}
	if request.Session != nil {
		session := *request.Session
		session.AccountBinding = candidate.SessionBinding()
		request.Session = &session
	}
	if request.Session == nil || request.Session.FallbackFrom == "" {
		request.Route = routeAdmission(selection, next, runID, request.ID, request.Brief)
	}
	request.Brief = prepareBrief(settings, request.Brief)
	request.Config, request.Limit = config, settings.Concurrency
	request.Producer = runs.AttemptProducer{
		Kind: "worker", Profile: candidate.Name, Harness: settings.Harness,
		Category: selection.Plan.Category, RouteSource: selection.Source,
	}
	if request.Route != nil && request.Attribution.Cause == "" {
		request.Attribution.Cause = request.Route.Record.Cause
		request.Attribution.Because = request.Route.Record.EvidenceRef
	}
	reserved, err := runs.Reserve(runID, request)
	if err != nil {
		return nil, err
	}
	var task *runs.Task
	if claimed := reserved.Tasks[request.ID]; isolatedSessionLaunch(claimed) || claimed.Route != nil {
		task, err = c.launchSessionWorker(runID, request.ID, pane, cwd, dir, candidate, argv, receiver)
	} else {
		var terminal transport.Terminal
		launchErr := reserved.Tasks[request.ID].VerifyWorkerDirectory(dir)
		if launchErr == nil {
			terminal, launchErr = c.terminal.start(workerName(runID, request.ID), pane, settings.Placement, cwd, settings.Harness, argv)
		}
		task, err = c.recordLaunch(runID, request.ID, terminal, launchErr)
	}
	if err != nil {
		return nil, err
	}
	if task.State == "blocked" || task.State == "failed" || task.State == "uncertain" {
		return taskResult(task, nil, attentionExit)
	}
	return c.dispatchReservedBrief(runID, task)
}

func (c cli) dispatchReservedBrief(runID string, task *runs.Task) (*runs.Task, error) {
	content, err := os.ReadFile(task.Brief)
	if err != nil {
		return nil, fmt.Errorf("read reserved brief: %w", err)
	}
	if task.Route != nil && task.Route.ReservedBriefDigest != runs.BriefContentDigest(content) {
		return nil, errors.New("brief differs from the reserved brief")
	}
	return c.dispatch(runID, task, string(content))
}

func settingsFlags(set *flag.FlagSet, prefix string, s *profile.Settings) {
	set.StringVar(&s.Harness, prefix+"harness", "", "worker harness")
	set.StringVar(&s.Model, prefix+"model", "", "model")
	set.StringVar(&s.Effort, prefix+"effort", "", "model reasoning effort")
	set.StringVar(&s.Speed, prefix+"speed", "", "service tier")
	set.StringVar(&s.Account, prefix+"account", "", "account alias")
	set.StringVar(&s.Sandbox, prefix+"sandbox", "", "harness sandbox")
	set.StringVar(&s.Skill, prefix+"skill", "", "skill identifier")
	set.StringVar(&s.Workflow, prefix+"workflow", "", "workflow identifier")
	set.StringVar(&s.Mode, prefix+"mode", "", "launch mode")
	set.StringVar(&s.Placement, prefix+"placement", "", "terminal placement")
	set.StringVar(&s.NativeProfile, prefix+"native-profile", "", "harness profile")
	set.IntVar(&s.Concurrency, prefix+"concurrency", 0, "profile concurrency")
}

func sameRecordedInstruction(earlier, prefix, prepared, digest string) bool {
	if earlier == strings.TrimSpace(prepared) {
		return true
	}
	if original, ok := strings.CutPrefix(earlier, prefix); ok {
		return runs.InstructionDigest(original) == digest
	}
	return false
}

func prepareRecordedBrief(task *runs.Task, brief string) (string, error) {
	var settings profile.Settings
	if err := json.Unmarshal(task.Config, &settings); err != nil {
		return "", fmt.Errorf("read recorded worker settings: %w", err)
	}
	return prepareBrief(settings, brief), nil
}

func validateTaskEffortBounds(task *runs.Task) error {
	var recorded profile.Settings
	if len(task.Config) != 0 {
		if err := json.Unmarshal(task.Config, &recorded); err != nil {
			return fmt.Errorf("read recorded worker settings: %w", err)
		}
	}
	name := recorded.Profile
	if producer := task.Attempts[1].Evidence.Producer.Profile; producer != "" {
		name = producer
	}
	if task.Route != nil && task.Route.SelectedProfile != "" {
		name = task.Route.SelectedProfile
	}
	return profile.ValidateCurrentEffortBounds(name, recorded)
}

func prepareBrief(settings profile.Settings, brief string) string {
	var prefix string
	if settings.Skill != "" {
		prefix += "Use the " + settings.Skill + " skill.\n"
	}
	if settings.Workflow != "" {
		prefix += "Follow the " + settings.Workflow + " workflow.\n"
	}
	if prefix == "" {
		return brief
	}
	return prefix + "\n" + brief
}

func readInput(flagName, file string) (string, error) {
	if file == "" {
		return "", fmt.Errorf("-%s is required", flagName)
	}
	content, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(content)) == "" {
		return "", fmt.Errorf("-%s requires nonempty content", flagName)
	}
	return string(content), nil
}

func refreshGit(runID string) (*runs.Run, error) {
	return runs.Reconcile(runID)
}

func loadTask(runID, taskID string) (*runs.Task, error) {
	run, err := runs.Load(runID)
	if err != nil {
		return nil, err
	}
	task := run.Tasks[taskID]
	if task == nil {
		return nil, fmt.Errorf("unknown task %q in run %q", taskID, runID)
	}
	if task.Command != nil {
		return nil, fmt.Errorf("task %q is a command; see result or command help", taskID)
	}
	return task, nil
}

func updateTask(runID, taskID string, change func(*runs.Task) error) (*runs.Task, error) {
	run, err := runs.Update(runID, func(run *runs.Run) error {
		task := run.Tasks[taskID]
		if task == nil {
			return fmt.Errorf("unknown task %q in run %q", taskID, runID)
		}
		before := *task
		terminal, _ := recordedTerminal(task)
		if err := change(task); err != nil {
			return err
		}
		// Ledger indentation and storeTerminal use different JSON formatting.
		if sameJSON(task.Terminal, before.Terminal) {
			task.Terminal = before.Terminal
		}
		if !observeDispatchAttribution(run, task, terminal) && reflect.DeepEqual(before, *task) {
			return runs.ErrUnchanged
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[taskID], nil
}
