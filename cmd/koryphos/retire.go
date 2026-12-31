package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

func (c cli) retire(runID, taskID, reason string, confirmStopped bool) (*runs.Task, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, errors.New("-reason is required")
	}
	previous, err := loadTask(runID, taskID)
	if err != nil {
		return nil, err
	}
	switch previous.State {
	case "reported", "reviewed", "retired":
		return nil, fmt.Errorf("cannot retire task %q in state %s", taskID, previous.State)
	}
	check, err := c.retirementEvidence(previous, confirmStopped)
	if err != nil {
		return nil, sessionDiagnostic(previous, err)
	}
	if check.confirmed {
		reason += " (manager confirmed worker stopped)"
	}
	revision := runs.ProbeCheckpointRevision(runID, previous)
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		current := run.Tasks[taskID]
		if current == nil || !sameObservationSnapshot(current, previous) {
			return errors.New("worker changed while verifying retirement eligibility")
		}
		observeWorkerCompletion(current, check.record)
		current.Checkpoint(revision)
		if record, err := recordedTerminal(current); err == nil {
			if check.exited {
				record.Status = "exited"
			}
			run.ObserveReviewerLaunch(current, preDeliveryStartupFailure(record, current.Attempts[current.Attempt]))
		}
		return run.Retire(taskID, reason)
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[taskID], nil
}

type retirementCheck struct {
	confirmed bool
	exited    bool
	record    terminalRecord
}

func (c cli) retirementEvidence(task *runs.Task, confirmStopped bool) (retirementCheck, error) {
	if len(task.Terminal) == 0 || string(task.Terminal) == "null" {
		if confirmStopped {
			return retirementCheck{confirmed: true}, nil
		}
		return retirementCheck{}, errors.New("no recorded terminal. Verify the worker stopped and use -confirm-stopped")
	}
	record, err := recordedTerminal(task)
	if err != nil {
		return retirementCheck{}, err
	}
	if record.Status == "exited" {
		c.verifyPendingSessionExit(task, &record)
		if record.Status == "exited" {
			return retirementCheck{exited: true}, nil
		}
	}
	observed, inspectErr := c.observe(record)
	if inspectErr == nil && observed.Status == "exited" {
		exit := record
		exit.Terminal = observed
		c.verifyPendingSessionExit(task, &exit)
		if exit.Status == "exited" {
			return retirementCheck{exited: true}, nil
		}
		return retirementCheck{}, errors.New("resumed worker exit is unverified")
	}
	next, accepted := observeSample(task, record, observed, inspectErr)

	hasProcess := record.PID != 0 || record.StartTime != ""
	var processErr error
	if hasProcess {
		var gone bool
		gone, processErr = c.terminal.processGone(record.ProcessIdentity)
		if gone && processErr == nil {
			return retirementCheck{record: next, exited: true}, nil
		}
	}

	if errors.Is(inspectErr, transport.ErrTerminalMissing) {
		switch {
		case processErr != nil:
			return retirementCheck{}, fmt.Errorf("terminal is gone but the recorded process could not be checked: %w", processErr)
		case hasProcess:
			return retirementCheck{}, fmt.Errorf("process PID %d is still alive. cmux can take several seconds to end the process after the tab closes. Try again shortly", record.PID)
		case confirmStopped:
			return retirementCheck{confirmed: true}, nil
		default:
			return retirementCheck{}, errors.New("terminal is gone and no process identity was recorded. Verify the worker stopped and use -confirm-stopped")
		}
	}
	if inspectErr != nil {
		return retirementCheck{}, fmt.Errorf("cannot verify terminal for retirement: %w", inspectErr)
	}

	switch {
	case !accepted:
		return retirementCheck{}, errors.New("terminal observation is stale")
	case next.Status == "working":
		return retirementCheck{}, errors.New("worker is still working")
	case next.Status == "blocked" && (next.State == "working" || next.Turn == running):
		return retirementCheck{}, errors.New("worker is at a dialog in the middle of a turn")
	case next.Status == "blocked" && !strings.HasPrefix(next.Kind, "startup/"):
		return retirementCheck{}, errors.New("worker is at a dialog. Retirement requires a startup dialog or a stopped worker")
	case next.Status == "idle" || next.Status == "blocked":
		switch {
		case next.Dispatch == sending || next.Dispatch == "":
			return retirementCheck{}, errors.New("brief submission is unconfirmed in a live terminal")
		case next.Turn == running:
			return retirementCheck{}, errors.New("worker has a running turn")
		case next.Turn == "" && next.Dispatch == submitted:
			return retirementCheck{}, errors.New("worker turn could not be verified")
		case next.Dispatch == submitted && !turnOver(next.Turn):
			return retirementCheck{}, errors.New("submitted brief may still start. Close the tab and try again after the worker process ends")
		default:
			return retirementCheck{record: next}, nil
		}
	default:
		return retirementCheck{}, fmt.Errorf("worker is %s. Retirement requires verified exit, a gone process, a prompt or a startup dialog", next.Status)
	}
}
