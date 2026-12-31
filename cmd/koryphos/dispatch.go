package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

type terminalAPI struct {
	process            func(string) transport.ProcessIdentity
	processGone        func(transport.ProcessIdentity) (bool, error)
	processGoneContext func(context.Context, transport.ProcessIdentity) (bool, error)
	doctor             func() (string, error)
	start              func(string, string, string, string, string, []string) (transport.Terminal, error)
	findWorker         func(string, string, string) (transport.Terminal, error)
	inspect            func(transport.Terminal, bool) (transport.Terminal, error)
	inspectContext     func(context.Context, transport.Terminal, bool) (transport.Terminal, error)
	send               func(transport.Terminal, string, time.Duration) (transport.Terminal, error)
	now                func() time.Time
	sleep              func(time.Duration)
	read               func(transport.Terminal) (string, error)
}

var systemTerminal = terminalAPI{
	process: transport.TerminalProcess, processGone: transport.ProcessIdentity.Gone,
	processGoneContext: func(ctx context.Context, p transport.ProcessIdentity) (bool, error) {
		return p.GoneContext(ctx)
	},
	doctor: transport.Doctor, start: transport.Start, findWorker: transport.FindWorker, inspect: transport.Inspect,
	inspectContext: transport.InspectContext, send: transport.Send, read: transport.Read, now: time.Now, sleep: time.Sleep,
}

const (
	pending   = "pending"
	sending   = "sending"
	submitted = "submitted"
	stopped   = "stopped"
)

const (
	readinessTimeout = 60 * time.Second

	notStarted = "not_started"
	running    = "running"
	finished   = "finished"
	turnError  = "error"
	ended      = "ended"

	attentionExit = 3
	deadlineExit  = 124
)

type terminalRecord struct {
	transport.Terminal
	transport.ProcessIdentity
	Dispatch          string `json:"dispatch,omitempty"`
	DeliveryUncertain bool   `json:"delivery_uncertain,omitempty"`
	Turn              string `json:"turn,omitempty"`
	BaselineState     string `json:"baseline_state,omitempty"`
	BaselineSequence  string `json:"baseline_seq,omitempty"`
	ExitVerified      bool   `json:"exit_verified,omitempty"`
}

func taskResult(task *runs.Task, err error, code int) (*runs.Task, error) {
	if err != nil {
		return nil, err
	}
	return task, resultError{error: errors.New(task.Blocker), value: task, code: code}
}

func (c cli) pause(deadline time.Time, interval time.Duration) bool {
	remaining := deadline.Sub(c.terminal.now())
	if remaining <= 0 {
		return false
	}
	c.terminal.sleep(min(remaining, interval))
	return true
}

func recordedTerminal(task *runs.Task) (terminalRecord, error) {
	var record terminalRecord
	if task.Command != nil {
		return record, fmt.Errorf("task %q is a command", task.ID)
	}
	if len(task.Terminal) != 0 {
		if err := json.Unmarshal(task.Terminal, &record); err != nil {
			return record, fmt.Errorf("decode recorded terminal for %q: %w", task.ID, err)
		}
	}
	if record.ID == "" {
		return record, fmt.Errorf("task %q has no recorded terminal identity", task.ID)
	}
	return record, nil
}

func storeTerminal(task *runs.Task, record terminalRecord) error {
	// Keep free-form transport replies out of the run ledger.
	record.Reply = ""
	if task.Session != nil && (record.Kind == "context_exhausted" || record.Kind == "turn/context_exhausted") {
		task.MarkSessionContextExhausted()
	}
	data, err := json.Marshal(record)
	if err == nil {
		task.Terminal = data
	}
	return err
}

// Record only new turn transitions observed by this command. In particular,
// loading a finished terminal from an old ledger does not date its completion.
func observeWorkerCompletion(task *runs.Task, record terminalRecord) {
	if record.Dispatch != submitted || record.Status != "idle" || !turnOver(record.Turn) {
		return
	}
	// Legacy terminal display can infer a turn without a submission baseline.
	// Completion timing requires a transition beyond a verified baseline.
	baseline, baselineErr := strconv.ParseUint(record.BaselineSequence, 10, 64)
	sequence, seqErr := strconv.ParseUint(record.Sequence, 10, 64)
	if baselineErr != nil || seqErr != nil || sequence <= baseline {
		return
	}
	previous, _ := recordedTerminal(task)
	entry := task.Attempts[task.Attempt]
	if turnOver(previous.Turn) || !entry.Evidence.Timing.Completion.At.IsZero() {
		return
	}
	entry.Evidence.Timing.Completion = runs.TurnObservation{
		Observation: runs.Observation{At: time.Now().UTC(), Source: "terminal"},
		Turn:        record.Turn,
	}
	task.SaveAttempt(task.Attempt, entry)
}

func sameTerminal(old, observed transport.Terminal) bool {
	return old.ID != "" && old.ID == observed.ID &&
		(old.Tab == "" || old.Tab == observed.Tab) &&
		(old.Pane == "" || old.Pane == observed.Pane) &&
		(old.Workspace == "" || old.Workspace == observed.Workspace) &&
		(old.Name == "" || old.Name == observed.Name) &&
		(old.Harness == "" || old.Harness == observed.Harness)
}

func verifyTerminal(old, observed transport.Terminal, err error) error {
	if err != nil {
		return err
	}
	if !sameTerminal(old, observed) {
		return transport.ErrIdentity
	}
	return nil
}

func (c cli) observe(record terminalRecord) (transport.Terminal, error) {
	observed, err := c.terminal.inspect(record.Terminal, record.Dispatch == pending)
	return observed, verifyTerminal(record.Terminal, observed, err)
}

func (c cli) recordLaunch(runID, taskID string, terminal transport.Terminal, launchErr error) (*runs.Task, error) {
	record := terminalRecord{Terminal: terminal, Dispatch: pending, Turn: notStarted}
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		task := run.Tasks[taskID]
		if task == nil {
			return fmt.Errorf("unknown task %q in run %q", taskID, runID)
		}
		if task.State == "retired" {
			return errors.New("worker retired during launch")
		}
		if len(task.Terminal) != 0 {
			return errors.New("worker already has a recorded terminal")
		}
		if !claimWorkerTerminal(run, task, terminal.ID) {
			return nil
		}
		if terminal.ID != "" && c.terminal.process != nil {
			record.ProcessIdentity = c.terminal.process(terminal.ID)
		}
		if task.State == "reserved" || task.State == "uncertain" {
			cause := ""
			if launchErr != nil {
				cause = ": " + strings.Join(strings.Fields(launchErr.Error()), " ")
			}
			switch {
			case terminal.ID == "":
				task.State, task.Blocker = "uncertain", "launch did not confirm a terminal"+cause+". Run resume to look for the worker"
			case launchErr != nil:
				task.State, task.Blocker = "uncertain", "launch returned an error with a terminal identity"+cause+". Run worker inspect or resume"
			default:
				applyObservation(task, &record, nil)
			}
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

func (c cli) dispatch(runID string, task *runs.Task, brief string) (*runs.Task, error) {
	record, err := recordedTerminal(task)
	if err == nil && pendingResume(task, record) {
		saved, err := checkPendingResume(runID, task)
		if err != nil {
			return saved, err
		}
	}
	if err != nil || !mayDispatch(task, record) {
		if task.State == "uncertain" || task.State == "failed" {
			return taskResult(task, nil, attentionExit)
		}
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("task %q cannot submit a brief in state %s (dispatch %q)", task.ID, task.State, record.Dispatch)
	}
	content, err := os.ReadFile(task.Brief)
	if err != nil {
		return nil, fmt.Errorf("read reserved brief: %w", err)
	}
	if string(content) != brief {
		return nil, errors.New("brief differs from the reserved brief")
	}

	return c.pollWorker(runID, task, record, readinessTimeout, &brief)
}

func (c cli) submit(runID string, task *runs.Task, record terminalRecord, ready transport.Terminal, brief string, deadline time.Time) (*runs.Task, error) {
	// Commit dispatch intent before the only call that can submit input.
	var invalidated runs.SessionInvalidation
	change := func(run *runs.Run) error {
		current := run.Tasks[task.ID]
		if current == nil {
			return errObservationConflict
		}
		if !sameSnapshot(current, task) {
			return errObservationConflict
		}
		prior, err := recordedTerminal(current)
		if err != nil || !mayDispatch(current, prior) {
			return errObservationConflict
		}
		if pendingResume(current, prior) {
			var err error
			invalidated, err = checkSessionDispatch(run, current)
			if err != nil {
				return err
			}
			if invalidated != "" {
				current.InvalidateSession(invalidated)
				return nil
			}
		} else if err := validateTaskEffortBounds(current); err != nil {
			return err
		}
		record.Terminal, record.Dispatch = ready, sending
		record.BaselineState, record.BaselineSequence = ready.State, ready.Sequence
		record.Turn = notStarted
		applyObservation(current, &record, nil)
		entry := current.Attempts[current.Attempt]
		if entry.Evidence.Timing.DispatchAt.IsZero() {
			entry.Evidence.Timing.DispatchAt = time.Now().UTC()
			current.SaveAttempt(current.Attempt, entry)
		}
		return storeTerminal(current, record)
	}
	update := runs.Update
	if task.Session != nil && task.Session.Mode == runs.SessionResumed {
		update = runs.UpdateWithStateLock
	}
	run, err := update(runID, change)
	if err != nil {
		return nil, err
	}
	claimed := run.Tasks[task.ID]
	if invalidated != "" {
		return claimed, invalidated
	}

	remaining := deadline.Sub(c.terminal.now())
	sendErr := transport.ErrNotSent
	if remaining > 0 {
		result, err := c.terminal.send(ready, brief, remaining)
		sendErr = verifyTerminal(ready, result, err)
		if errors.Is(sendErr, transport.ErrNotSent) && !sameTerminal(ready, result) {
			sendErr = transport.ErrIdentity
		}
	}
	switch {
	case sendErr == nil:
		record.Dispatch = submitted
	case errors.Is(sendErr, transport.ErrNotSent):
		record.Dispatch = pending
		record.BaselineState, record.BaselineSequence = "", ""
	}
	return recordSubmission(runID, claimed, record)
}

func recordSubmission(runID string, claimed *runs.Task, record terminalRecord) (*runs.Task, error) {
	return updateTask(runID, claimed.ID, func(task *runs.Task) error {
		current, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		if task.State == "retired" || task.Attempt != claimed.Attempt || !sameTerminal(record.Terminal, current.Terminal) {
			return errors.New("worker dispatch record changed during submission")
		}
		if current.Dispatch == submitted && record.Dispatch != pending {
			return nil // The answer arrived first and recorded the delivery.
		}
		if current.Dispatch != sending {
			return errors.New("worker dispatch record changed during submission")
		}
		// An observation made while send was in flight may already include the turn.
		record.Terminal = current.Terminal
		if record.Dispatch == sending && record.Status != "exited" {
			record.Status = "unknown"
		}
		observeTurn(&record, current, false)
		if record.Dispatch == submitted {
			recordDelivery(task, "transport", time.Now().UTC())
			observeWorkerCompletion(task, record)
		}
		applyObservation(task, &record, nil)
		return storeTerminal(task, record)
	})
}

func recordDelivery(task *runs.Task, source string, at time.Time) {
	entry := task.Attempts[task.Attempt]
	if entry.Evidence.Timing.Delivered.At.IsZero() {
		entry.Evidence.Timing.Delivered = runs.Observation{At: at, Source: source}
		task.SaveAttempt(task.Attempt, entry)
	}
}

func mayDispatch(task *runs.Task, record terminalRecord) bool {
	return record.Dispatch == pending &&
		(task.State == "active" || task.State == "blocked" || task.State == "uncertain")
}

func sameSnapshot(current, previous *runs.Task) bool {
	return current.Attempt == previous.Attempt && current.State == previous.State &&
		current.Blocker == previous.Blocker && sameJSON(current.Terminal, previous.Terminal)
}

func sameObservationSnapshot(current, previous *runs.Task) bool {
	return sameSnapshot(current, previous) &&
		(current.Attempts[current.Attempt].Response == nil) == (previous.Attempts[previous.Attempt].Response == nil)
}

func sameJSON(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	var left, right bytes.Buffer
	return json.Compact(&left, a) == nil && json.Compact(&right, b) == nil && bytes.Equal(left.Bytes(), right.Bytes())
}

// observeSample rejects observations older than the last verified root status.
func observeSample(task *runs.Task, record terminalRecord, observed transport.Terminal, err error) (terminalRecord, bool) {
	switch {
	case record.Status == "exited":
		// A later lookup cannot undo an exit verified for this identity.
		return record, true
	case err != nil:
		record.Status = "unknown"
		return record, true
	}
	last, lastErr := strconv.ParseUint(record.Sequence, 10, 64)
	sequence, seqErr := strconv.ParseUint(observed.Sequence, 10, 64)
	if lastErr == nil && seqErr == nil && sequence < last {
		// Worker wait still needs to flag an unverifiable submission when
		// cmux regresses below its baseline before the turn starts.
		baseline, baselineErr := strconv.ParseUint(record.BaselineSequence, 10, 64)
		if record.Dispatch == submitted && record.Turn == notStarted && baselineErr == nil && sequence < baseline {
			record.Turn = ""
		}
		return record, false
	}
	previous := record
	record.Terminal = observed
	observeTurn(&record, previous, task.Attempts[task.Attempt].Response != nil)
	// Evaluate the sample on its own evidence, but retain the high-water
	// sequence when cmux omits its root status.
	if seqErr != nil && lastErr == nil {
		record.Sequence = previous.Sequence
	}
	return record, true
}

func turnOver(turn string) bool {
	return turn == finished || turn == turnError || turn == ended
}

// observeTurn is where evidence of completion is evaluated for the current attempt.
func observeTurn(record *terminalRecord, previous terminalRecord, hasResponse bool) {
	switch record.Dispatch {
	case pending, sending:
		record.Turn = notStarted
		return
	case submitted:
	default:
		return
	}
	if record.Status == "exited" {
		if !turnOver(record.Turn) {
			record.Turn = ended
		}
		return
	}

	state := record.State
	last, lastErr := strconv.ParseUint(previous.Sequence, 10, 64)
	sequence, seqErr := strconv.ParseUint(record.Sequence, 10, 64)
	if previous.Turn == finished && hasResponse &&
		((state == "idle" && record.Status == "idle") || seqErr != nil || lastErr != nil || sequence <= last) {
		record.Turn = finished
		return
	}
	if record.BaselineSequence == "" {
		switch state {
		case "done":
			record.Turn = finished
		case "error":
			record.Turn = turnError
		case "idle":
			record.Turn = ended
		case "working", "blocked":
			record.Turn = running
		default:
			record.Turn = notStarted
		}
	} else {
		baseline, baselineErr := strconv.ParseUint(record.BaselineSequence, 10, 64)
		switch {
		case seqErr != nil || baselineErr != nil || sequence < baseline:
			record.Turn = ""
		case sequence == baseline:
			record.Turn = notStarted
		case record.Status == "blocked" || state == "working":
			record.Turn = running
		case state == "done":
			record.Turn = finished
		case state == "error":
			record.Turn = turnError
		case state == "idle":
			record.Turn = ended
			if (record.BaselineState == "done" || record.BaselineState == "error") && sequence-baseline == 1 {
				record.Turn = notStarted
			}
		default:
			record.Turn = ""
		}
	}
	if record.Turn == ended && state == "idle" && previous.Turn == finished {
		if lastErr == nil && seqErr == nil && ((previous.State == "done" && sequence > last && sequence-last == 1) ||
			(previous.State == "idle" && sequence == last)) {
			record.Turn = finished
		}
	}
}

var errObservationConflict = errors.New("worker changed while observing terminal")

func (c cli) recordObservation(runID string, previous *runs.Task, record terminalRecord, observed transport.Terminal, observationErr error, resultReason string) (*runs.Task, error) {
	if record.Status == "exited" {
		observationErr = nil
	}
	next, accepted := observeSample(previous, record, observed, observationErr)
	if !accepted {
		return previous, nil
	}
	c.verifyPendingSessionExit(previous, &next)
	return saveObservation(runID, previous, next, observationErr, resultReason)
}

func saveObservation(runID string, previous *runs.Task, record terminalRecord, observationErr error, resultReason string) (*runs.Task, error) {
	return updateTask(runID, previous.ID, func(task *runs.Task) error {
		if !sameObservationSnapshot(task, previous) {
			return errObservationConflict
		}
		return saveTerminalObservation(task, record, observationErr, resultReason)
	})
}

func saveTerminalObservation(task *runs.Task, record terminalRecord, observationErr error, resultReason string) error {
	if task.State == "retired" {
		return nil
	}
	if task.Session != nil && task.Session.Mode == runs.SessionResumed {
		if pendingResume(task, record) && record.Status == "exited" && !record.ExitVerified {
			record.Status = "unknown"
		}
		id := task.Session.SessionID
		record.Kind = redactSessionText(record.Kind, id)
		if observationErr != nil {
			observationErr = errors.New(redactSessionText(observationErr.Error(), id))
		}
		resultReason = redactSessionText(resultReason, id)
		if task.Attempt == 1 && (record.Dispatch == pending || record.Dispatch == stopped) &&
			record.Status == "exited" && observationErr == nil && task.Session.InvalidatedReason == "" {
			task.InvalidateSession(runs.SessionMissing)
		}
	}
	if observationErr == nil {
		observeWorkerCompletion(task, record)
	}
	applyObservation(task, &record, observationErr)
	if resultReason != "" {
		task.Blocker = resultReason
	}
	previous := task.Terminal
	if err := storeTerminal(task, record); err != nil {
		return err
	}
	if sameJSON(task.Terminal, previous) {
		task.Terminal = previous
	}
	return nil
}

func applyObservation(task *runs.Task, record *terminalRecord, observationErr error) {
	switch task.State {
	case "reported", "reviewed", "failed", "retired":
		return
	case "stale":
		if observationErr == nil && record.Status == "exited" && record.Dispatch != sending {
			switch task.StaleFrom {
			case "reserved", "active", "uncertain", "blocked":
				// Keep the Git evidence stale while releasing the stopped worker's slot.
				task.StaleFrom = "failed"
			}
		}
		return
	}
	if observationErr == nil && record.Status == "exited" && record.Dispatch == pending {
		record.Dispatch = stopped
	}
	task.State, task.Blocker = observationOutcome(*record, observationErr)
}

func observationOutcome(record terminalRecord, observationErr error) (state, reason string) {
	switch {
	case record.Dispatch == sending || record.Dispatch == "":
		return "uncertain", "brief submission is unconfirmed. Verify the worker stopped before retiring it"
	case observationErr != nil:
		return "uncertain", "cannot confirm terminal state: " + strings.Join(strings.Fields(observationErr.Error()), " ") + ". Run resume to recheck"
	case record.Status == "exited":
		if record.Turn == finished {
			return "failed", "terminal exited after the turn finished. Inspect the work and report the outcome"
		}
		return "failed", "terminal exited before the turn finished. Use worker retire, or verify the work and report with -confirm-stopped"
	case record.Status == "unknown" || record.Status == "":
		return "uncertain", "terminal state is unknown. Run worker inspect or resume"
	case record.Status == "blocked":
		kind := strings.Join(strings.Fields(record.Kind), " ")
		if kind == "" {
			kind = "dialog"
		}
		reason := "terminal needs attention (" + kind + "). Resolve the dialog manually"
		switch {
		case record.Dispatch == pending:
			return "blocked", reason + ", then run worker send"
		case record.Dispatch == submitted && record.Turn == "" && record.Sequence != "":
			return "uncertain", "turn sequence could not be verified. " + reason + ", then run resume"
		default:
			return "blocked", reason + ", then run worker wait"
		}
	case record.Dispatch == pending:
		return "active", "brief pending submission. Run worker send"
	case record.Dispatch == submitted && record.Turn == "":
		return "uncertain", "turn sequence or state could not be verified. Run worker inspect or resume"
	case record.Turn == turnError:
		return "active", "turn failed. Inspect the work before reporting or sending a follow-up"
	case record.Turn == ended || record.Dispatch == stopped:
		return "active", "turn ended without completion. Inspect the work before reporting or sending a follow-up"
	default:
		return "active", ""
	}
}

// wait reports an observed extra turn that goes from working to idle as ended
// (exit 3). The response from the completed brief remains available.
func (c cli) wait(runID, taskID string, timeout time.Duration) (*runs.Task, error) {
	task, err := loadTask(runID, taskID)
	if err == nil {
		err = rejectRetired(task)
	}
	if err != nil {
		return nil, err
	}
	record, err := recordedTerminal(task)
	if err != nil {
		if task.State == "uncertain" {
			return taskResult(task, nil, attentionExit)
		}
		return nil, err
	}

	return c.pollWorker(runID, task, record, timeout, nil)
}

func rejectRetired(task *runs.Task) error {
	if task.State == "retired" {
		return fmt.Errorf("task %q is retired", task.ID)
	}
	return nil
}

func needsAttention(state string, record terminalRecord) bool {
	return state == "blocked" || state == "failed" || state == "uncertain" ||
		record.Dispatch == stopped || record.Turn == ended || record.Turn == turnError
}

func observedResult(task *runs.Task, err error) (*runs.Task, error) {
	if err == nil {
		err = rejectRetired(task)
	}
	if err != nil {
		return nil, err
	}
	record, err := recordedTerminal(task)
	if err != nil {
		return nil, err
	}
	state, _ := observationOutcome(record, nil)
	if needsAttention(task.State, record) || needsAttention(state, record) {
		return taskResult(task, nil, attentionExit)
	}
	return task, nil
}

func reloadPollingRecord(current, previous *runs.Task, record terminalRecord) (terminalRecord, error) {
	if current.Attempt != previous.Attempt {
		return terminalRecord{}, fmt.Errorf("worker attempt changed from %d to %d while polling", previous.Attempt, current.Attempt)
	}
	next, err := recordedTerminal(current)
	if err != nil || !sameTerminal(record.Terminal, next.Terminal) {
		return terminalRecord{}, errors.New("worker terminal identity changed while polling")
	}
	return next, nil
}

func (c cli) pollWorker(runID string, task *runs.Task, record terminalRecord, timeout time.Duration, brief *string) (*runs.Task, error) {
	interval := time.Second
	if brief != nil {
		interval = 500 * time.Millisecond
	}
	deadline := c.terminal.now().Add(timeout)
	failures := 0
	observedLocally := false
	for {
		current, err := loadTask(runID, task.ID)
		if err == nil {
			err = rejectRetired(current)
		}
		if err != nil {
			return nil, err
		}
		if !sameObservationSnapshot(current, task) {
			record, err = reloadPollingRecord(current, task, record)
			if err != nil {
				return nil, err
			}
			failures = 0
			observedLocally = false
		}
		task = current
		if brief != nil && !mayDispatch(task, record) {
			if pendingResume(task, record) {
				if saved, err := checkPendingResume(runID, task); err != nil {
					return saved, err
				}
			}
			if record.Dispatch == stopped && record.Status == "exited" {
				return observedResult(task, nil)
			}
			return nil, errors.New("worker changed while waiting for readiness")
		}

		lastCheck := !c.terminal.now().Before(deadline)
		observed := record.Terminal
		var inspectErr error
		if record.Status != "exited" {
			observed, inspectErr = c.observe(record)
		}
		if inspectErr == nil {
			failures = 0
		} else {
			failures++
		}

		identityFailed := errors.Is(inspectErr, transport.ErrIdentity)
		if brief == nil && lastCheck && inspectErr != nil && !identityFailed {
			// A temporary query failure cannot erase an outcome already saved by
			// another command. Reload in case the update landed during this query.
			saved, err := loadTask(runID, task.ID)
			if err == nil {
				err = rejectRetired(saved)
			}
			if err != nil {
				return nil, err
			}
			known := record
			changed := !sameObservationSnapshot(saved, task)
			if changed {
				known, err = reloadPollingRecord(saved, task, record)
				if err != nil {
					return nil, err
				}
			}
			state, _ := observationOutcome(known, nil)
			savedState := saved.State
			if !changed && observedLocally {
				local := *saved
				applyObservation(&local, &known, nil)
				savedState = local.State
			}
			if needsAttention(savedState, known) || needsAttention(state, known) ||
				(known.Dispatch == submitted && known.Turn == finished) {
				return observedResult(saved, nil)
			}
			if changed {
				continue
			}
		}

		if inspectErr == nil || failures >= 3 || identityFailed {
			next, accepted := observeSample(task, record, observed, inspectErr)
			c.verifyPendingSessionExit(task, &next)
			state, reason := observationOutcome(next, inspectErr)
			if needsAttention(state, next) || (brief == nil && next.Dispatch == submitted && next.Turn == finished) {
				saved, err := saveObservation(runID, task, next, inspectErr, reason)
				if errors.Is(err, errObservationConflict) {
					continue
				}
				return observedResult(saved, err)
			}
			if brief != nil && accepted && next.Status == "idle" && c.terminal.now().Before(deadline) {
				if pendingResume(task, record) {
					saved, err := checkPendingResume(runID, task)
					if errors.Is(err, errObservationConflict) {
						continue
					}
					if err != nil {
						return saved, err
					}
				}
				if err := runs.ReconcileForDispatch(runID, task.ID); err != nil {
					return nil, err
				}
				if c.terminal.now().Before(deadline) {
					saved, err := c.submit(runID, task, record, next.Terminal, *brief, deadline)
					if errors.Is(err, errObservationConflict) {
						continue
					}
					if err != nil {
						return saved, err
					}
					saved, err = observedResult(saved, nil)
					if err != nil {
						return saved, err
					}
					next, err := recordedTerminal(saved)
					if err != nil || next.Dispatch != pending {
						return saved, err
					}
				}
			}
			// Keep intermediate turn transitions even when no ledger write is needed.
			record = next
			observedLocally = inspectErr == nil
		}
		if lastCheck {
			reason := "wait deadline passed. Run worker wait to keep checking the turn"
			switch {
			case brief != nil:
				reason = "brief is pending after the readiness deadline. Run worker send to try again"
			case record.Dispatch == pending:
				reason = "wait deadline passed with the brief pending. Run worker send when ready"
			case record.Turn == notStarted:
				reason = "wait deadline passed with turn not_started. The brief may be in the input box. Run worker inspect and do not send it again"
			}
			saved, err := saveObservation(runID, task, record, nil, reason)
			if errors.Is(err, errObservationConflict) {
				continue
			}
			return taskResult(saved, err, deadlineExit)
		}
		c.pause(deadline, interval)
	}
}

func (c cli) inspect(runID, taskID string) (any, error) {
	task, err := loadTask(runID, taskID)
	if err != nil {
		return nil, err
	}
	record, err := recordedTerminal(task)
	if err != nil {
		return nil, err
	}
	observed, inspectErr := c.observe(record)
	current, err := c.recordObservation(runID, task, record, observed, inspectErr, "")
	if err != nil {
		return nil, err
	}
	if inspectErr != nil {
		return nil, sessionDiagnostic(current, inspectErr)
	}
	screen, err := c.terminal.read(observed)
	return workerInspection{current, screen}, sessionDiagnostic(current, err)
}

func (c cli) resume(runID string) (*runs.Run, error) {
	run, err := refreshGit(runID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(run.Tasks))
	for id := range run.Tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		task := run.Tasks[id]
		if task.Command != nil || task.State == "retired" {
			continue
		}
		record, err := recordedTerminal(task)
		if err != nil {
			if err := c.recoverLaunch(runID, task); err != nil {
				return nil, err
			}
			continue
		}
		observed, inspectErr := c.observe(record)
		if _, err := c.recordObservation(runID, task, record, observed, inspectErr, ""); err != nil && !errors.Is(err, errObservationConflict) {
			return nil, err
		}
	}
	return runs.Load(runID)
}

func (c cli) recoverLaunch(runID string, previous *runs.Task) error {
	switch previous.State {
	case "uncertain", "reserved", "active", "blocked":
	default:
		return nil
	}
	name := workerName(runID, previous.ID)
	record := terminalRecord{Dispatch: pending, Turn: notStarted}
	var recoveryErr error
	harness := responseHarness(previous, record)
	switch {
	case len(previous.Terminal) != 0:
		recoveryErr = errors.New("recorded terminal identity is incomplete")
	case harness == "":
		recoveryErr = errors.New("no recorded worker harness")
	case c.terminal.findWorker == nil:
		recoveryErr = errors.New("terminal lookup is unavailable")
	default:
		record.Terminal, recoveryErr = c.terminal.findWorker(name, previous.Tree, harness)
	}
	_, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		task := run.Tasks[previous.ID]
		if task == nil || !sameSnapshot(task, previous) || task.Tree != previous.Tree || !sameJSON(task.Config, previous.Config) {
			return errObservationConflict
		}
		if recoveryErr != nil {
			cause := strings.Join(strings.Fields(sessionDiagnostic(task, recoveryErr).Error()), " ")
			task.State = "uncertain"
			task.Blocker = "launch has no verifiable terminal identity for " + name + ": " + cause + ". Locate the worker or use a separate worktree for a replacement"
			return nil
		}
		if !claimWorkerTerminal(run, task, record.ID) {
			return nil
		}
		if c.terminal.process != nil {
			record.ProcessIdentity = c.terminal.process(record.ID)
		}
		c.verifyPendingSessionExit(task, &record)
		return saveTerminalObservation(task, record, nil, "")
	})
	if errors.Is(err, errObservationConflict) {
		return nil
	}
	return err
}
