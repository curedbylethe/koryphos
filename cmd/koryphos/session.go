package main

import (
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

func previewSession(run *runs.Run, request runs.Reservation, selection routeSelection) (any, error) {
	candidate := selection.Plan.Candidates[selection.index]
	config, err := json.Marshal(candidate.Settings)
	if err != nil {
		return nil, err
	}
	request.Config = config
	request.Session.AccountBinding = candidate.SessionBinding()
	plan, err := run.PreviewSession(request)
	if err != nil {
		return nil, err
	}
	type preview struct {
		Predecessor       string                   `json:"predecessor,omitempty"`
		Mode              string                   `json:"mode"`
		ReuseCount        int                      `json:"reuse_count"`
		ExpiresAt         time.Time                `json:"expires_at,omitzero"`
		Reason            string                   `json:"reason"`
		InvalidatedReason runs.SessionInvalidation `json:"invalidated_reason,omitempty"`
		SessionRedacted   bool                     `json:"session_redacted"`
	}
	return struct {
		routePreview
		Session preview `json:"session"`
	}{selection.preview(), preview{plan.Predecessor, plan.Mode, plan.ReuseCount, plan.ExpiresAt, plan.Reason, plan.InvalidatedReason, true}}, nil
}

// launchSessionWorker holds the launch claim through startup. Do not retain
// transport errors containing arguments from a native launch.
func (c cli) launchSessionWorker(runID, taskID, pane, cwd string, dir *os.File, candidate profile.Candidate, receiver []string) (*runs.Task, error) {
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		task := run.Tasks[taskID]
		if task == nil || task.State != "reserved" || len(task.Terminal) != 0 ||
			task.Session == nil || !isolatedSessionLaunch(task) ||
			(task.Route != nil && task.Route.LaunchClaimID != runID+"/"+taskID) {
			return errors.New("session launch claim changed")
		}
		reason, err := run.CheckSessionDispatch(task, time.Now().UTC())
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
		var argv []string
		if reason == "" {
			argv, err = candidate.WorkerCommandWithSession(task.Tree, task.Session.SessionID, receiver...)
			if err != nil {
				reason = runs.SessionSettingsChanged
			}
		}
		if reason != "" {
			if task.Session.Mode == runs.SessionResumed {
				task.InvalidateSession(reason)
			}
			task.State, task.Blocker = "failed", reason.Error()
			return nil
		}
		settings := candidate.Settings
		terminal, launchErr := c.terminal.start(workerName(runID, taskID), pane, settings.Placement, cwd, settings.Harness, argv)
		claimed, claimErr := run.SessionTerminalClaimed(taskID, terminal.ID)
		if claimed || claimErr != nil {
			task.State, task.Blocker = "uncertain", "could not verify a new terminal for the worker"
			if claimed && task.IsReview() {
				task.Blocker = runs.SessionReviewIsolation.Error()
			}
			return nil
		}
		terminal.Kind = redactSessionText(terminal.Kind, task.Session.SessionID)
		record := terminalRecord{Terminal: terminal, Dispatch: pending, Turn: notStarted}
		if terminal.ID != "" && c.terminal.process != nil {
			record.ProcessIdentity = c.terminal.process(terminal.ID)
		}
		switch {
		case record.Status == "exited" && c.routeWorkerStopped(record):
			record.ExitVerified = true
			applyObservation(task, &record, nil)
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

func (c cli) finishSessionStart(runID string, request runs.Reservation, selection routeSelection, next routeContinuation, pane string, task *runs.Task, startErr error) (*runs.Task, error) {
	if !canFallbackSession(task) {
		return task, startErr
	}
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
	var settings profile.Settings
	if err := json.Unmarshal(saved.Config, &settings); err != nil {
		return nil, err
	}
	name := saved.Attempts[1].Evidence.Producer.Profile
	plan, err := profile.ResolveRoute(context.Background(), routeProject(saved.Tree, saved.Session.Binding.Repo), saved.Tree,
		profile.RouteRequest{Profile: &name, Category: settings.Category, Worker: settings})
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
		Session: &runs.SessionAdmission{InstructionDigest: runs.InstructionDigest(instruction)},
	}
	return c.finishSessionStart(runID, request, selection, next, pane, saved, dispatchErr)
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

func checkPendingResume(runID string, task *runs.Task) (*runs.Task, error) {
	var reason runs.SessionInvalidation
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		current := run.Tasks[task.ID]
		if current == nil || !sameSnapshot(current, task) {
			return errObservationConflict
		}
		var err error
		reason, err = run.CheckSessionDispatch(current, time.Now().UTC())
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

func redactSessionOutput(value any) any {
	switch v := value.(type) {
	case *runs.Task:
		return publicSessionTask(v)
	case *runs.Run:
		return publicSessionRun(v)
	case struct {
		*runs.Run
		Objectives      *[]runs.ObjectiveStatus `json:"objectives,omitempty"`
		ObjectivesError string                  `json:"objectives_error,omitempty"`
	}:
		v.Run = publicSessionRun(v.Run)
		return v
	case workerInspection:
		if v.Task.Session != nil {
			v.Screen = redactSessionText(v.Screen, v.Task.Session.SessionID)
		}
		v.Task = publicSessionTask(v.Task)
		return v
	case workerResponse:
		// A continuation claim may bind the ID of an older response.
		if private, err := runs.PrivateSessionID(v.Run, v.Session); private || err != nil {
			v.Text = redactSessionText(v.Text, v.Session)
			v.Session = ""
		}
		return v
	default:
		return value
	}
}

func publicSessionRun(run *runs.Run) *runs.Run {
	if run == nil {
		return nil
	}
	public := *run
	public.Tasks = make(map[string]*runs.Task, len(run.Tasks))
	for id, task := range run.Tasks {
		public.Tasks[id] = publicSessionTask(task)
	}
	return &public
}

func publicSessionTask(task *runs.Task) *runs.Task {
	if task == nil {
		return nil
	}
	public := *task
	if task.Session != nil {
		session := *task.Session
		public.Blocker = redactSessionText(public.Blocker, session.SessionID)
		public.Report = redactSessionText(public.Report, session.SessionID)
		session.SessionID = ""
		public.Session = &session
	}
	public.Attempts = maps.Clone(task.Attempts)
	for number, entry := range public.Attempts {
		if entry.Response != nil {
			response := *entry.Response
			response.Session = ""
			entry.Response = &response
		}
		entry.PriorTurns = slices.Clone(entry.PriorTurns)
		for index := range entry.PriorTurns {
			entry.PriorTurns[index].Session = ""
		}
		public.Attempts[number] = entry
	}
	return &public
}
