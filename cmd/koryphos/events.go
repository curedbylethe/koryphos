package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

const (
	runWaitInterval  = 50 * time.Millisecond
	runProbeTimeout  = 2 * time.Second
	runProbeSlots    = 4
	runProbeFailures = 3
)

func (c cli) runEvents(action, runID string, args []string) (any, error) {
	set := flags("run " + action)
	var since *string
	set.Func("since", "resume after this cursor", func(value string) error {
		since = &value
		return nil
	})
	if action == "events" {
		limit := set.Int("limit", runs.EventCapacity, "maximum events per page")
		if err := parse(set, args); err != nil {
			return nil, err
		}
		if *limit < 1 {
			return nil, errors.New("event limit must be positive")
		}
		run, err := runs.Load(runID)
		if err != nil {
			return nil, err
		}
		return run.EventPage(since, *limit), nil
	}
	anyWorker := set.Bool("any", true, "wait across all workers and the active command")
	timeout := set.Duration("timeout", 30*time.Second, "maximum duration to wait")
	if err := parse(set, args); err != nil {
		return nil, err
	}
	if !*anyWorker || *timeout <= 0 {
		return nil, errors.New("run wait requires -any=true and a positive timeout")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return c.waitRun(ctx, runID, since, *timeout)
}

type runProbe struct {
	task     *runs.Task
	runStart time.Time
	record   terminalRecord
	err      error
}

type runProbeFailure struct {
	sample runProbe
	count  int
}

func (c cli) waitRun(parent context.Context, runID string, since *string, timeout time.Duration) (runs.EventPage, error) {
	deadline, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return c.waitRunUntil(parent, deadline, runID, since, runProbeTimeout)
}

// Background probes only produce samples. The waiter commits a batch under
// one lock, and checks for ledger-only changes independently of probe latency.
func (c cli) waitRunUntil(parent, deadline context.Context, runID string, since *string, probeTimeout time.Duration) (runs.EventPage, error) {
	ctx, cancel := context.WithCancel(deadline)
	var probes sync.WaitGroup
	defer func() {
		cancel()
		probes.Wait()
	}()
	run, err := runs.Load(runID)
	if err != nil {
		return runs.EventPage{}, err
	}
	bootstrap := since == nil
	page := run.EventPage(since, runs.EventCapacity)
	legacy := bootstrap && run.EventFeed == nil
	if bootstrap && !legacy {
		cursor := page.Cursor
		since = &cursor
	}
	ready := func() bool {
		return page.Reset || len(page.Events) != 0 || (bootstrap && len(page.Items) != 0)
	}

	samples := make(chan runProbe, runProbeSlots)
	inFlight := make(map[string]bool)
	probed := make(map[string]bool)
	failures := make(map[string]runProbeFailure)
	last := ""
	ticker := time.NewTicker(runWaitInterval)
	defer ticker.Stop()
	pending := make([]runProbe, 0, runProbeSlots)
	collect := func(sample runProbe) error {
		id := sample.task.ID
		if errors.Is(sample.err, transport.ErrExecutable) || errors.Is(sample.err, transport.ErrProtocol) {
			return sessionDiagnostic(sample.task, sample.err)
		}
		if sample.record.ID != "" {
			pending = append(pending, sample)
		} else {
			delete(inFlight, id)
		}
		if sample.err != nil && sample.record.ID == "" {
			failure := failures[id]
			failures[id] = runProbeFailure{sample: sample, count: failure.count + 1}
		} else {
			delete(failures, id)
		}
		return nil
	}
	for {
		if parent.Err() != nil {
			return runs.EventPage{}, resultError{error: parent.Err(), code: 130}
		}
		if ready() {
			return page, nil
		}
		if ctx.Err() != nil {
			return page, resultError{error: context.Cause(ctx), value: page, code: deadlineExit}
		}
		if err := c.startRunProbes(ctx, probeTimeout, run, inFlight, probed, failures, &last, samples, &probes); err != nil {
			return runs.EventPage{}, err
		}
		if len(pending) == 0 {
			select {
			case <-ctx.Done():
			case <-ticker.C:
				clear(probed)
			case sample := <-samples:
				if err := collect(sample); err != nil {
					return runs.EventPage{}, err
				}
			}
		} else {
			select {
			case <-ticker.C:
				clear(probed)
			default:
			}
		}

		// Drain only the results already available. Slow siblings keep their slots.
		for count := len(samples); count > 0; count-- {
			if err := collect(<-samples); err != nil {
				return runs.EventPage{}, err
			}
		}
		if len(pending) > 0 && ctx.Err() == nil {
			// A contended observation write must not hold up reads of committed events.
			_, err = runs.UpdateContext(ctx, runID, runWaitInterval/2, func(current *runs.Run) error {
				return applyRunProbes(current, pending)
			})
			switch {
			case err == nil:
				for _, sample := range pending {
					delete(inFlight, sample.task.ID)
				}
				pending = pending[:0]
			case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
				// Retry this batch after checking the ledger. Keep its slots so
				// a replacement probe cannot race a completed sample.
			default:
				return runs.EventPage{}, err
			}
		}

		latest, err := runs.Load(runID)
		if err != nil && ctx.Err() == nil {
			return runs.EventPage{}, err
		}
		if err == nil {
			run = latest
		}
		// A waiter on a legacy snapshot starts at the first newly committed
		// sequence. The legacy cursor remains an explicit reset for other readers.
		if legacy && run.EventFeed != nil {
			cursor := run.EventFeed.Cursor(0)
			since, legacy = &cursor, false
		}
		page = run.EventPage(since, runs.EventCapacity)
	}
}

func (c cli) startRunProbes(ctx context.Context, probeTimeout time.Duration, run *runs.Run, inFlight, probed map[string]bool, failures map[string]runProbeFailure, last *string, samples chan<- runProbe, probes *sync.WaitGroup) error {
	if len(inFlight) >= runProbeSlots {
		return nil
	}
	ids := slices.Sorted(maps.Keys(run.Tasks))
	// Start at the task after the last launch so a large run gets fair probes.
	start, found := slices.BinarySearch(ids, *last)
	if found {
		start++
	}
	var exhausted error
	observing := len(inFlight) > 0
	for offset := range ids {
		id := ids[(start+offset)%len(ids)]
		task := run.Tasks[id]
		if task.Command != nil {
			observing = observing || ((task.State == "active" || task.State == "uncertain") &&
				task.Command.Execution.FinishedAt.IsZero())
			continue
		}
		if inFlight[id] || !probeWorker(task) {
			continue
		}
		record, err := recordedTerminal(task)
		if err != nil || record.Status == "exited" || record.Dispatch == sending {
			continue
		}
		if failure, ok := failures[id]; ok {
			switch {
			case !failure.sample.matches(run, task):
				delete(failures, id)
			case failure.count >= runProbeFailures:
				exhausted = fmt.Errorf("observe worker %q after %d attempts: %w", id, failure.count, sessionDiagnostic(task, failure.sample.err))
				continue
			}
		}
		observing = true
		if probed[id] {
			continue
		}
		inFlight[id], probed[id], *last = true, true, id
		probes.Add(1)
		go func() {
			defer probes.Done()
			c.probeRunWorker(ctx, probeTimeout, run.CreatedAt, task, record, samples)
		}()
		if len(inFlight) >= runProbeSlots {
			return nil
		}
	}
	// A worker that exhausted its retries cannot stop another worker or a
	// native command from publishing an event.
	if !observing {
		return exhausted
	}
	return nil
}

func probeWorker(task *runs.Task) bool {
	switch task.State {
	case "reserved", "active", "blocked", "uncertain":
		return true
	case "stale":
		switch task.StaleFrom {
		case "reserved", "active", "blocked", "uncertain":
			return true
		}
	}
	return false
}

func (c cli) probeRunWorker(ctx context.Context, timeout time.Duration, start time.Time, task *runs.Task, previous terminalRecord, samples chan<- runProbe) {
	probe, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	inspect := c.terminal.inspectContext
	if inspect == nil {
		inspect = transport.InspectContext
	}
	observed, err := inspect(probe, previous.Terminal, previous.Dispatch == pending)
	err = verifyTerminal(previous.Terminal, observed, err)
	sample := runProbe{task: task, runStart: start, err: err}
	if err == nil || errors.Is(err, transport.ErrIdentity) {
		if next, accepted := observeSample(task, previous, observed, err); accepted {
			if observed.Status == "exited" {
				sample.err = c.verifyObservedExitContext(probe, task, &next, err)
			}
			switch {
			case sample.err == nil:
				sample.record = next
			case errors.Is(sample.err, transport.ErrIdentity):
				sample.record, _ = observeSample(task, previous, observed, sample.err)
			}
		}
	}
	select {
	case samples <- sample:
	case <-ctx.Done():
	}
}

func (sample runProbe) matches(run *runs.Run, task *runs.Task) bool {
	return task != nil && run.CreatedAt.Equal(sample.runStart) &&
		task.UpdatedAt.Equal(sample.task.UpdatedAt) && sameObservationSnapshot(task, sample.task)
}

func applyRunProbes(run *runs.Run, samples []runProbe) error {
	changed := false
	for _, sample := range samples {
		task := run.Tasks[sample.task.ID]
		if sample.record.ID == "" || !sample.matches(run, task) {
			continue
		}
		terminal, state, blocker := task.Terminal, task.State, task.Blocker
		staleFrom := task.StaleFrom
		before, _ := recordedTerminal(task)
		if err := saveTerminalObservation(task, sample.record, sample.err, ""); err != nil {
			return err
		}
		observed := observeDispatchAttribution(run, task, before)
		changed = changed || observed || !sameJSON(terminal, task.Terminal) || state != task.State ||
			blocker != task.Blocker || staleFrom != task.StaleFrom
	}
	if !changed {
		return runs.ErrUnchanged
	}
	return nil
}
