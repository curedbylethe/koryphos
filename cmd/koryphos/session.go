package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/curedbylethe/koryphos/internal/profile"
	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

type sessionFlags struct {
	fresh, fallback bool
	predecessor     string
}

func (s *sessionFlags) bind(set *flag.FlagSet) {
	set.BoolVar(&s.fresh, "fresh-session", false, "start a fresh native session (the default)")
	set.StringVar(&s.predecessor, "resume-from", "", "resume the exact native session of [RUN/]TASK")
	set.BoolVar(&s.fallback, "fallback-fresh", false, "start fresh if the requested resume is rejected before delivery")
}

func (s *sessionFlags) admission(runID, replaces, brief string) (*runs.SessionAdmission, error) {
	switch {
	case s.fresh && (s.predecessor != "" || s.fallback):
		return nil, errors.New("-fresh-session is mutually exclusive with -resume-from and -fallback-fresh")
	case s.fallback && s.predecessor == "":
		return nil, errors.New("-fallback-fresh requires -resume-from")
	}
	ref, err := runs.NormalizeTaskRef(runID, s.predecessor)
	if err != nil {
		return nil, err
	}
	if ref != "" && replaces != "" {
		replacement, err := runs.NormalizeTaskRef(runID, replaces)
		if err != nil || ref != replacement {
			return nil, errors.New("-replaces and -resume-from must refer to the same task")
		}
	}
	return &runs.SessionAdmission{Predecessor: ref, FallbackFresh: s.fallback, InstructionDigest: runs.InstructionDigest(brief)}, nil
}

const (
	codexSessionRunningBlocker      = "session_missing: another Codex process is still holding this session; close it before -resume-from or use -fallback-fresh"
	codexSessionUnverifiableBlocker = "session_missing: could not verify whether another Codex process holds this session; close prior sessions or use -fallback-fresh"
)

func holderRecordedLaunch(task *runs.Task) bool {
	for _, entry := range task.Attempts {
		if entry.Response != nil || len(entry.PriorTurns) > 0 || !entry.Evidence.Timing.DispatchAt.IsZero() {
			return true
		}
	}
	return false
}

func (c cli) codexSessionLock(run *runs.Run, excludeTaskID, sessionID string) (state, reason, blocker string) {
	if sessionID == "" {
		return "", "", ""
	}
	holders, err := run.CodexSessionHolders(excludeTaskID, sessionID)
	if err != nil {
		return "unverifiable", "codex_session_unverifiable", codexSessionUnverifiableBlocker
	}
	unverifiable := false
	for _, holder := range holders {
		if len(holder.Terminal) == 0 || string(holder.Terminal) == "null" {
			if holderRecordedLaunch(holder) {
				unverifiable = true
			}
			continue
		}
		record, err := recordedTerminal(holder)
		if err != nil {
			unverifiable = true
			continue
		}
		if record.ProcessIdentity != (transport.ProcessIdentity{}) {
			if c.terminal.processGone == nil {
				unverifiable = true
				continue
			}
			gone, err := c.terminal.processGone(record.ProcessIdentity)
			if err != nil {
				unverifiable = true
				continue
			}
			if gone {
				continue
			}
		} else {
			if c.terminal.inspect == nil {
				unverifiable = true
				continue
			}
			observed, err := c.terminal.inspect(record.Terminal, false)
			if errors.Is(err, transport.ErrTerminalMissing) {
				continue
			}
			if err != nil || observed.Status == "exited" {
				unverifiable = true
				continue
			}
		}
		return "running", "codex_session_running", codexSessionRunningBlocker
	}
	if unverifiable {
		return "unverifiable", "codex_session_unverifiable", codexSessionUnverifiableBlocker
	}
	return "", "", ""
}

func (c cli) resolveSessionLock(run *runs.Run, request *runs.Reservation, selection routeSelection) error {
	if request.Session == nil || request.Session.Predecessor == "" || request.Session.FallbackFrom != "" {
		return nil
	}
	plan, err := previewSessionPlan(run, *request, selection)
	if err != nil {
		return err
	}
	if plan.Mode != runs.SessionResumed || plan.Binding.Harness != "codex" {
		return nil
	}
	state, reason, blocker := c.codexSessionLock(run, request.ID, plan.SessionID)
	if state == "" {
		return nil
	}
	if !request.Session.FallbackFresh {
		return errors.New(blocker)
	}
	session := *request.Session
	session.LockReason = reason
	request.Session = &session
	return nil
}

func previewSessionPlan(run *runs.Run, request runs.Reservation, selection routeSelection) (*runs.SessionAffinity, error) {
	candidate := selection.Plan.Candidates[selection.index]
	config, err := json.Marshal(candidate.Settings)
	if err != nil {
		return nil, err
	}
	request.Config = config
	session := *request.Session
	session.AccountBinding = candidate.SessionBinding()
	request.Session = &session
	return run.PreviewSession(request)
}

type sessionStartPreview struct {
	routePreview
	Session sessionPreview `json:"session"`
}

type sessionPreview struct {
	Predecessor       string                   `json:"predecessor,omitempty"`
	Mode              string                   `json:"mode"`
	ReuseCount        int                      `json:"reuse_count"`
	ExpiresAt         time.Time                `json:"expires_at,omitzero"`
	Reason            string                   `json:"reason"`
	InvalidatedReason runs.SessionInvalidation `json:"invalidated_reason,omitempty"`
	SessionRedacted   bool                     `json:"session_redacted"`
}

func (c cli) previewSession(run *runs.Run, request runs.Reservation, selection routeSelection) (any, error) {
	plan, err := previewSessionPlan(run, request, selection)
	if err != nil {
		return nil, err
	}
	return sessionStartPreview{selection.preview(),
		sessionPreview{plan.Predecessor, plan.Mode, plan.ReuseCount, plan.ExpiresAt, plan.Reason, plan.InvalidatedReason, true}}, nil
}

// launchSessionWorker holds the launch claim through startup. Do not retain
// transport errors containing arguments from a native launch.
func (c cli) launchSessionWorker(runID, taskID, pane, cwd string, dir *os.File, candidate profile.Candidate, argv, receiver []string) (*runs.Task, error) {
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		task := run.Tasks[taskID]
		if task == nil || task.State != "reserved" || len(task.Terminal) != 0 ||
			(task.Route == nil && !isolatedSessionLaunch(task)) ||
			(task.Route != nil && task.Route.LaunchClaimID != runID+"/"+taskID) {
			return errors.New("worker launch claim changed. Use resume to reconcile the worker")
		}
		isolated := isolatedSessionLaunch(task)
		var reason runs.SessionInvalidation
		var blocker string
		if isolated {
			var err error
			reason, err = run.CheckSessionDispatch(task, time.Now().UTC())
			if err != nil {
				return err
			}
			switch {
			case reason != "":
			case task.VerifyWorkerDirectory(dir) != nil:
				reason = runs.SessionWorktreeChanged
			case candidate.SessionBinding() != task.Session.Binding.AccountBinding:
				reason = runs.SessionSettingsChanged
			}
			if reason == "" && task.Session != nil && task.Session.Mode == runs.SessionResumed && task.Session.Binding.Harness == "codex" {
				if state, _, lockBlocker := c.codexSessionLock(run, task.ID, task.Session.SessionID); state != "" {
					reason, blocker = runs.SessionMissing, lockBlocker
				}
			}
			if reason == "" && task.Session != nil && (task.Session.Mode == runs.SessionResumed || task.Session.Mode == runs.SessionFallbackFresh) {
				if _, err := resolveSessionRoute(task); err != nil {
					reason = runs.SessionSettingsChanged
				}
			}
			if reason == "" {
				argv, err = candidate.WorkerCommandWithSession(task.Tree, task.Session.SessionID, receiver...)
				if err != nil {
					reason = runs.SessionSettingsChanged
				}
			}
		} else if err := task.VerifyWorkerDirectory(dir); err != nil {
			task.State, task.Blocker = "failed", "worktree verification failed before launch"
			run.AddRouteOutcome(task, runs.RouteEvidence{Outcome: runs.VerificationFailure, Confirmed: true}, "stop", "worktree_changed")
			return nil
		} else if err := candidate.VerifyBinding(); err != nil {
			task.State, task.Blocker = "failed", "account binding changed before launch"
			run.AddRouteOutcome(task, runs.RouteEvidence{Outcome: runs.AuthPermissionRequired, Confirmed: true}, "stop", "account_binding_changed")
			return nil
		}
		if route := task.Route; route != nil &&
			(route.InheritedAccountBinding != "" || route.Predecessor != "" && route.Settings.Harness == "codex" && route.Settings.Account == "") &&
			candidate.VerifyInheritedBinding(route.InheritedAccountBinding) != nil {
			task.State, task.Blocker = "failed", "account binding changed before launch"
			run.AddRouteOutcome(task, runs.RouteEvidence{Outcome: runs.AuthPermissionRequired, Confirmed: true}, "stop", "account_binding_changed")
			return nil
		}
		if reason != "" {
			if task.Session.Mode == runs.SessionResumed {
				task.InvalidateSession(reason)
			}
			if blocker == "" {
				blocker = reason.Error()
			}
			task.State, task.Blocker = "failed", blocker
			return nil
		}
		settings := candidate.Settings
		terminal, launchErr := c.terminal.start(workerName(runID, taskID), pane, settings.Placement, cwd, settings.Harness, argv)
		if !claimWorkerTerminal(run, task, terminal.ID) {
			return nil
		}
		if task.Session != nil {
			terminal.Kind = redactSessionText(terminal.Kind, task.Session.SessionID)
		}
		record := terminalRecord{Terminal: terminal, Dispatch: pending, Turn: notStarted}
		if terminal.ID != "" && c.terminal.process != nil {
			record.ProcessIdentity = c.terminal.process(terminal.ID)
		}
		switch {
		case !isolated:
			switch {
			case terminal.ID != "" && terminal.Status == "exited" && !c.routeWorkerStopped(record):
				record.Status = "unknown"
				task.State, task.Blocker = "uncertain", routeProcessExitUnverified+". Run resume to reconcile the worker"
			case launchErr != nil || terminal.ID == "":
				task.State, task.Blocker = "uncertain", "launch could not be verified. Run resume to reconcile the worker"
			default:
				applyObservation(task, &record, nil)
				run.ObserveReviewerLaunch(task, record.Status == "exited" && record.Dispatch == stopped)
			}
		case record.Status == "exited" && c.routeWorkerStopped(record):
			record.ExitVerified = true
			applyObservation(task, &record, nil)
			run.ObserveReviewerLaunch(task, record.Status == "exited" && record.Dispatch == stopped)
			if task.Session.Mode == runs.SessionResumed {
				task.InvalidateSession(runs.SessionMissing)
			}
		case launchErr != nil || record.ID == "" || record.Status == "exited":
			if task.Session.Mode == runs.SessionResumed {
				task.InvalidateSession(runs.SessionMissing)
			}
			task.State, task.Blocker = "uncertain", "session launch could not be verified. Run resume to reconcile the worker"
			if record.Status == "exited" {
				record.Status = "unknown"
			}
		default:
			applyObservation(task, &record, nil)
			run.ObserveReviewerLaunch(task, record.Status == "exited" && record.Dispatch == stopped)
		}
		if record.ID != "" {
			return storeTerminal(task, record)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[taskID], nil
}

func claimWorkerTerminal(run *runs.Run, task *runs.Task, id string) bool {
	claimed, err := run.SessionTerminalClaimed(task.ID, id)
	if !claimed && err == nil {
		return true
	}
	task.State, task.Blocker = "uncertain", "could not verify a new terminal for the worker"
	if claimed && task.IsReview() {
		task.Blocker = runs.SessionReviewIsolation.Error()
	}
	return false
}

func (c cli) fallbackSession(runID string, request runs.Reservation, selection routeSelection, next routeContinuation, pane string, task *runs.Task) (*runs.Task, error) {
	// Pin the current checkout again after drift. Reserve checks the original
	// worktree claim and permits a successor only when ownership allows it.
	dir, cwd, err := runs.PinWorkerDirectory(request.Tree)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	session := *request.Session
	session.FallbackFrom = task.ID
	request.Session = &session
	request.ID = routeSuccessorID(task.ID, runID+"/"+task.ID, 1)
	return c.startCandidate(runID, request, selection, next, pane, cwd, dir)
}

func canFallbackSession(task *runs.Task) bool {
	if task == nil || task.Session == nil || task.Session.Mode != runs.SessionResumed ||
		!task.Session.FallbackFresh || task.Session.InvalidatedReason == "" ||
		task.Session.InvalidatedReason == runs.SessionReviewIsolation || task.Attempt != 1 {
		return false
	}
	entry := task.Attempts[1]
	if entry.Response != nil || !entry.Evidence.Timing.DispatchAt.IsZero() {
		return false
	}
	record, err := recordedTerminal(task)
	if err != nil {
		return len(task.Terminal) == 0 && (task.State == "failed" || task.State == "uncertain")
	}
	return record.Dispatch == pending || record.Dispatch == stopped
}

func redactSessionText(text, id string) string {
	if id == "" {
		return text
	}
	return strings.ReplaceAll(text, id, "[redacted session]")
}

func (c cli) prepareSessionFallback(runID string, task *runs.Task) (*runs.Task, error) {
	record, err := recordedTerminal(task)
	if err != nil || record.Status != "exited" {
		return task, nil
	}
	if !record.ExitVerified && !c.routeWorkerStopped(record) {
		return nil, errors.New("resumed worker exit is unverified")
	}
	if task.State == "failed" {
		return task, nil
	}
	return updateTask(runID, task.ID, func(current *runs.Task) error {
		if !sameSnapshot(current, task) || !canFallbackSession(current) {
			return errObservationConflict
		}
		current.State, current.Blocker = "failed", current.Session.InvalidatedReason.Error()
		return nil
	})
}

func (c cli) finishSessionStart(runID string, request runs.Reservation, selection routeSelection, next routeContinuation, pane string, task *runs.Task, startErr error, recheck func() (profile.RoutePlan, error)) (*runs.Task, error) {
	if !canFallbackSession(task) {
		return task, startErr
	}
	if task.Session.InvalidatedReason == runs.SessionSettingsChanged {
		return nil, runs.SessionSettingsChanged
	}
	rechecked, err := recheck()
	if err != nil || !sameRoutePlan(selection.Plan, rechecked) {
		return nil, fmt.Errorf("%w: route revalidation failed before fresh session fallback", runs.SessionSettingsChanged)
	}
	selection.Plan = rechecked
	original, err := c.prepareSessionFallback(runID, task)
	if err == nil {
		var fresh *runs.Task
		fresh, err = c.fallbackSession(runID, request, selection, next, pane, original)
		if fresh != nil || err == nil {
			return fresh, err
		}
	}
	return nil, fmt.Errorf("%w: fresh session fallback could not be reserved: %w", task.Session.InvalidatedReason, err)
}

// A later worker send can discover drift after worker start returned with a
// pending brief. Resolve the saved launch settings before reserving a fallback.
func (c cli) dispatchSessionBrief(runID string, task *runs.Task, instruction string) (*runs.Task, error) {
	saved, dispatchErr := c.dispatchReservedBrief(runID, task)
	if !canFallbackSession(saved) {
		return saved, dispatchErr
	}
	if saved.Session == nil || saved.Session.Resolution == nil || saved.Session.Resolution.PlanFingerprint == "" {
		return nil, fmt.Errorf("%w: original route fingerprint unavailable for deferred fresh session fallback", runs.SessionSettingsChanged)
	}
	plan, err := resolveSessionRoute(saved)
	if err != nil {
		return nil, err
	}
	next := routeContinuation{}
	selection := chooseRoute(plan, next, runID, saved.ID, saved.Tree)
	if selection.index < 0 {
		return nil, errors.New("saved profile is unavailable for fresh session fallback")
	}
	record, _ := recordedTerminal(saved)
	pane := record.Pane
	if pane == "" {
		pane = "current"
	}
	pane, err = resolvePane(pane)
	if err != nil {
		return nil, err
	}
	request := runs.Reservation{
		ID: saved.ID, Tree: saved.Tree, Brief: instruction, Deps: saved.Deps,
		Session: &runs.SessionAdmission{
			InstructionDigest: runs.InstructionDigest(instruction),
			Resolution:        saved.Session.Resolution,
		},
	}
	return c.finishSessionStart(runID, request, selection, next, pane, saved, dispatchErr, func() (profile.RoutePlan, error) {
		return resolveSessionRoute(saved)
	})
}

func (c cli) verifyPendingSessionExit(task *runs.Task, record *terminalRecord) {
	if pendingResume(task, *record) && record.Status == "exited" && !record.ExitVerified {
		record.ExitVerified = c.routeWorkerStopped(*record)
		if !record.ExitVerified {
			record.Status = "unknown"
		}
	}
}

func sessionDiagnostic(task *runs.Task, err error) error {
	if err != nil && task.Session != nil && task.Session.SessionID != "" {
		if text := redactSessionText(err.Error(), task.Session.SessionID); text != err.Error() {
			return errors.New(text)
		}
	}
	return err
}

func isolatedSessionLaunch(task *runs.Task) bool {
	return task.IsReview() || (task.Session != nil && (task.Session.Mode == runs.SessionResumed || task.Session.Mode == runs.SessionFallbackFresh))
}

func pendingResume(task *runs.Task, record terminalRecord) bool {
	return record.Dispatch == pending && task.Attempt == 1 && task.Session != nil &&
		task.Session.Mode == runs.SessionResumed
}

func checkSessionDispatch(run *runs.Run, task *runs.Task) (runs.SessionInvalidation, error) {
	reason, err := run.CheckSessionDispatch(task, time.Now().UTC())
	if reason != "" || err != nil {
		return reason, err
	}
	if _, err := resolveSessionRoute(task); err != nil {
		return runs.SessionSettingsChanged, nil
	}
	return "", nil
}

func resolveSessionRoute(task *runs.Task) (profile.RoutePlan, error) {
	var settings profile.Settings
	binding := task.Session.Binding
	if err := json.Unmarshal(task.Config, &settings); err != nil || !binding.MatchesSettings(settings, binding.AccountBinding) {
		return profile.RoutePlan{}, runs.SessionSettingsChanged
	}
	name := task.Attempts[1].Evidence.Producer.Profile
	if task.Route != nil && task.Route.SelectedProfile != "" {
		name = task.Route.SelectedProfile
	}
	request := profile.RouteRequest{Category: settings.Category}
	if task.Route != nil {
		request.Phase = task.Route.Phase
		if task.Route.Category != "" {
			request.Category = task.Route.Category
		}
	}
	if resolution := task.Session.Resolution; resolution != nil {
		request.Phase, request.Invocation, request.Worker = resolution.Phase, resolution.Invocation, resolution.Worker
		request.RequireRoutedTrust = resolution.RequireRoutedTrust
		if resolution.PlanFingerprint == "" {
			// v0.3.1 resolutions recorded overrides without selection intent or
			// fingerprint; preserve the recorded producer profile and category.
			request.Profile = &name
		} else {
			request.Category = resolution.Category
			if resolution.ExplicitProfile {
				profileName := resolution.Profile
				request.Profile = &profileName
			}
		}
	} else {
		request.Profile = &name
	}
	plan, err := profile.ResolveRoute(context.Background(), routeProject(task.Tree, binding.Repo), task.Tree, request)
	if err != nil || len(plan.Candidates) == 0 {
		return profile.RoutePlan{}, runs.SessionSettingsChanged
	}
	if resolution := task.Session.Resolution; resolution != nil && resolution.PlanFingerprint != "" {
		if routePlanFingerprint(plan) != resolution.PlanFingerprint {
			return profile.RoutePlan{}, runs.SessionSettingsChanged
		}
	}
	var candidate profile.Candidate
	found := false
	switch {
	case len(plan.Candidates) == 1:
		candidate, found = plan.Candidates[0], true
	case task.Route != nil && task.Route.CandidateIndex >= 0 && task.Route.CandidateIndex < len(plan.Candidates):
		candidate, found = plan.Candidates[task.Route.CandidateIndex], true
	default:
		selection := chooseRoute(plan, routeContinuation{}, "", "", task.Tree)
		if selection.index >= 0 {
			candidate, found = plan.Candidates[selection.index], true
		}
	}
	if !found || (name != "" && candidate.Name != name) ||
		candidate.Status != "eligible" || !binding.MatchesSettings(candidate.Settings, candidate.SessionBinding()) {
		return profile.RoutePlan{}, runs.SessionSettingsChanged
	}
	return plan, nil
}

func checkPendingResume(runID string, task *runs.Task) (*runs.Task, error) {
	var reason runs.SessionInvalidation
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		current := run.Tasks[task.ID]
		if current == nil || !sameSnapshot(current, task) {
			return errObservationConflict
		}
		var err error
		reason, err = checkSessionDispatch(run, current)
		if err != nil {
			return err
		}
		if reason == "" || reason == current.Session.InvalidatedReason {
			return runs.ErrUnchanged
		}
		current.InvalidateSession(reason)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return run.Tasks[task.ID], reason
	}
	return run.Tasks[task.ID], nil
}

type workerInspection struct {
	Task   *runs.Task `json:"task"`
	Screen string     `json:"screen"`
}

func privateSessionReplacements(ids map[string]bool) []string {
	ordered := slices.Sorted(maps.Keys(ids))
	slices.SortStableFunc(ordered, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, id := range ordered {
		pairs = append(pairs, id, "[redacted session]")
	}
	return pairs
}

func privateSessionRedactor(ids map[string]bool) *strings.Replacer {
	return strings.NewReplacer(privateSessionReplacements(ids)...)
}

func sessionOutputRedactor(private map[string]bool, lookupErr error) func(string) string {
	if lookupErr == nil {
		return privateSessionRedactor(private).Replace
	}
	return func(value string) string {
		if value == "" {
			return ""
		}
		return "[redacted: incomplete session lookup]"
	}
}

func sanitizeGuidanceWithHomes(value string, homes []string) string {
	if value == "" || len(homes) == 0 {
		return value
	}
	pairs := make([]string, 0, 2*len(homes))
	for _, path := range homes {
		pairs = append(pairs, path, "[redacted account path]")
	}
	return strings.NewReplacer(pairs...).Replace(value)
}

func sanitizeStoredSettings(settings profile.Settings, homes []string) profile.Settings {
	settings.Guidance = sanitizeGuidanceWithHomes(settings.Guidance, homes)
	return settings
}

func sanitizeStoredRouteDecisions(decisions []runs.RouteDecision, homes []string) []runs.RouteDecision {
	return publicRouteDecisions(decisions, func(value string) string {
		return sanitizeGuidanceWithHomes(value, homes)
	})
}

func guidanceRedactor(private map[string]bool, lookupErr error) func(string) string {
	if lookupErr != nil {
		return sessionOutputRedactor(private, lookupErr)
	}
	var replace func(string) string
	return func(value string) string {
		if value == "" {
			return value
		}
		if replace == nil {
			homes, err := profile.AccountHomes()
			if err != nil {
				replace = func(string) string { return "[redacted: incomplete account lookup]" }
			} else {
				pairs := make([]string, 0, 2*(len(homes)+len(private)))
				for _, path := range homes {
					pairs = append(pairs, path, "[redacted account path]")
				}
				pairs = append(pairs, privateSessionReplacements(private)...)
				replace = strings.NewReplacer(pairs...).Replace
			}
		}
		return replace(value)
	}
}

// Only these public outputs can carry guidance without a run ID.
func outputHasGuidance(value any) bool {
	switch v := value.(type) {
	case routePreview:
		return v.hasGuidance()
	case sessionStartPreview:
		return v.hasGuidance()
	case []profile.ProfileSummary:
		return slices.ContainsFunc(v, func(summary profile.ProfileSummary) bool { return summary.Settings.Guidance != "" })
	case doctorResult:
		return v.CheckResult != nil && v.Settings.Guidance != ""
	}
	return false
}

func redactSessionOutput(value any, private map[string]bool, lookupErr error) any {
	redact := sessionOutputRedactor(private, lookupErr)
	redactGuidance := guidanceRedactor(private, lookupErr)
	redactTurn := redact
	if lookupErr != nil {
		redactTurn = func(string) string { return "" }
	}
	switch v := value.(type) {
	case *runs.Task:
		return publicSessionTask(v, redact, redactTurn, redactGuidance)
	case *runs.Run:
		return publicSessionRun(v, redact, redactTurn, redactGuidance)
	case runStatus:
		v.Run = publicSessionRun(v.Run, redact, redactTurn, redactGuidance)
		if v.objectivesErrorBounded {
			v.ObjectivesError = privateSessionRedactor(private).Replace(v.ObjectivesError)
		} else {
			v.ObjectivesError = redact(v.ObjectivesError)
		}
		if v.Objectives != nil {
			objectives := slices.Clone(*v.Objectives)
			for i := range objectives {
				objectives[i].CurrentError = redact(objectives[i].CurrentError)
				objectives[i].ExtraRounds = publicExtraRounds(objectives[i].ExtraRounds, redact)
			}
			v.Objectives = &objectives
		}
		return v
	case workerInspection:
		v.Screen = redact(v.Screen)
		v.Task = publicSessionTask(v.Task, redact, redactTurn, redactGuidance)
		return v
	case routePreview:
		return publicRoutePreview(v, redactGuidance)
	case sessionStartPreview:
		v.routePreview = publicRoutePreview(v.routePreview, redactGuidance)
		return v
	case []profile.ProfileSummary:
		public := slices.Clone(v)
		for i := range public {
			public[i].Settings.Guidance = redactGuidance(public[i].Settings.Guidance)
		}
		return public
	case doctorResult:
		if v.CheckResult != nil {
			check := *v.CheckResult
			check.Settings.Guidance = redactGuidance(check.Settings.Guidance)
			v.CheckResult = &check
		}
		return v
	case workerResponse:
		if private[v.Session] || lookupErr != nil {
			v.Session = ""
		}
		v.Text = redact(v.Text)
		v.Turn = redactTurn(v.Turn)
		return v
	case resultEvidence:
		v.OperationID = redact(v.OperationID)
		if v.Response != nil {
			response := *v.Response
			if private[response.Session] || lookupErr != nil {
				response.Session = ""
			}
			response.Turn = redactTurn(response.Turn)
			v.Response = &response
		}
		if v.ReportedClaims != nil {
			claims := *v.ReportedClaims
			claims.Text = redact(claims.Text)
			v.ReportedClaims = &claims
		}
		v.Blockers.Message = redact(v.Blockers.Message)
		v.Blockers.StaleReason = redact(v.Blockers.StaleReason)
		return v
	default:
		return value
	}
}

func sessionOutputRun(args []string) string {
	if len(args) < 2 {
		return ""
	}
	switch args[0] {
	case "status", "resume", "result", "analytics":
		return args[1]
	case "worker", "run", "command":
		if len(args) >= 3 {
			return args[2]
		}
	}
	return ""
}

func publicRoutePreview(v routePreview, redactGuidance func(string) string) routePreview {
	v.Guidance = redactGuidance(v.Guidance)
	v.Route.Plan.Candidates = slices.Clone(v.Route.Plan.Candidates)
	for i := range v.Route.Plan.Candidates {
		settings := &v.Route.Plan.Candidates[i].Settings
		settings.Guidance = redactGuidance(settings.Guidance)
	}
	v.Route.Decisions = publicRouteDecisions(v.Route.Decisions, redactGuidance)
	return v
}

func publicRouteDecisions(decisions []runs.RouteDecision, redactGuidance func(string) string) []runs.RouteDecision {
	public := slices.Clone(decisions)
	for i := range public {
		decision := &public[i]
		if decision.Profile != nil && decision.Profile.Settings.Guidance != "" {
			candidate := *decision.Profile
			candidate.Settings.Guidance = redactGuidance(candidate.Settings.Guidance)
			decision.Profile = &candidate
		}
	}
	return public
}

func publicSessionRun(run *runs.Run, redact, redactTurn, redactGuidance func(string) string) *runs.Run {
	if run == nil {
		return nil
	}
	public := *run
	public.Tasks = make(map[string]*runs.Task, len(run.Tasks))
	for id, task := range run.Tasks {
		public.Tasks[id] = publicSessionTask(task, redact, redactTurn, redactGuidance)
	}
	public.RouteDecisions = publicRouteDecisions(run.RouteDecisions, redactGuidance)
	if run.Attribution != nil {
		attribution := *run.Attribution
		attribution.Candidates = maps.Clone(attribution.Candidates)
		attribution.Dispositions = slices.Clone(attribution.Dispositions)
		for i := range attribution.Dispositions {
			d := &attribution.Dispositions[i]
			d.FindingIDs = slices.Clone(d.FindingIDs)
			for j := range d.FindingIDs {
				d.FindingIDs[j] = redact(d.FindingIDs[j])
			}
			d.OperationID = redact(d.OperationID)
			d.Reason, d.Rule = redact(d.Reason), redact(d.Rule)
		}
		attribution.Exceptions = slices.Clone(attribution.Exceptions)
		for i := range attribution.Exceptions {
			e := &attribution.Exceptions[i]
			e.Reason, e.Rule = redact(e.Reason), redact(e.Rule)
		}
		attribution.ReviewerLaunches = slices.Clone(attribution.ReviewerLaunches)
		for i := range attribution.ReviewerLaunches {
			launch := &attribution.ReviewerLaunches[i]
			launch.Reason = redact(launch.Reason)
		}
		attribution.Defects = slices.Clone(attribution.Defects)
		for i := range attribution.Defects {
			attribution.Defects[i].FindingID = redact(attribution.Defects[i].FindingID)
		}
		attribution.Retries = slices.Clone(attribution.Retries)
		attribution.Acceptances = slices.Clone(attribution.Acceptances)
		attribution.PostAcceptanceChecks = slices.Clone(attribution.PostAcceptanceChecks)
		public.Attribution = &attribution
	}
	return &public
}

func publicExtraRounds(rounds []runs.ExtraRound, redact func(string) string) []runs.ExtraRound {
	public := slices.Clone(rounds)
	for i := range public {
		public[i].Reason = redact(public[i].Reason)
	}
	return public
}

func publicSessionTask(task *runs.Task, redact, redactTurn, redactGuidance func(string) string) *runs.Task {
	if task == nil {
		return nil
	}
	public := *task
	if task.Route != nil && task.Route.Settings.Guidance != "" {
		route := *task.Route
		route.Settings.Guidance = redactGuidance(route.Settings.Guidance)
		public.Route = &route
	}
	if len(task.Config) != 0 {
		var config any
		decoder := json.NewDecoder(bytes.NewReader(task.Config))
		decoder.UseNumber()
		if err := decoder.Decode(&config); err != nil {
			public.Config = nil
		} else if redactConfigGuidance(config, redactGuidance) {
			public.Config, _ = json.Marshal(config)
		}
	}
	if task.Session != nil {
		session := *task.Session
		session.SessionID = ""
		if session.Resolution != nil {
			resolution := *session.Resolution
			resolution.Invocation.Guidance = redactGuidance(resolution.Invocation.Guidance)
			resolution.Worker.Guidance = redactGuidance(resolution.Worker.Guidance)
			session.Resolution = &resolution
		}
		public.Session = &session
	}
	public.Blocker = redact(public.Blocker)
	public.Report = redact(public.Report)
	public.StaleReason = redact(public.StaleReason)
	public.ExtraRounds = publicExtraRounds(task.ExtraRounds, redact)
	if len(task.Terminal) != 0 {
		var record terminalRecord
		if err := json.Unmarshal(task.Terminal, &record); err != nil {
			public.Terminal = nil
		} else {
			record.Kind, record.Reply = redact(record.Kind), redact(record.Reply)
			public.Terminal, _ = json.Marshal(record)
		}
	}
	public.Attempts = maps.Clone(task.Attempts)
	for number, entry := range public.Attempts {
		if entry.Response != nil {
			response := *entry.Response
			response.Session = ""
			response.Turn = redactTurn(response.Turn)
			entry.Response = &response
		}
		entry.PriorTurns = slices.Clone(entry.PriorTurns)
		entry.Evidence.OperationID = redact(entry.Evidence.OperationID)
		entry.Evidence.Blockers.Message = redact(entry.Evidence.Blockers.Message)
		entry.Evidence.Blockers.StaleReason = redact(entry.Evidence.Blockers.StaleReason)
		for index := range entry.PriorTurns {
			entry.PriorTurns[index].Session = ""
			entry.PriorTurns[index].Turn = redactTurn(entry.PriorTurns[index].Turn)
		}
		public.Attempts[number] = entry
	}
	return &public
}

func redactConfigGuidance(value any, redact func(string) string) bool {
	changed := false
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if text, ok := child.(string); key == "guidance" && ok {
				if safe := redact(text); safe != text {
					node[key], changed = safe, true
				}
			} else if redactConfigGuidance(child, redact) {
				changed = true
			}
		}
	case []any:
		for _, child := range node {
			if redactConfigGuidance(child, redact) {
				changed = true
			}
		}
	}
	return changed
}
