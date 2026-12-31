package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

const (
	runWaitInterval = 50 * time.Millisecond
	runProbeTimeout = 2 * time.Second
	runProbeSlots   = 4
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

// Background probes only produce samples. The waiter commits a batch under
// one lock, and checks for ledger-only changes independently of probe latency.
func (c cli) waitRun(parent context.Context, runID string, since *string, timeout time.Duration) (runs.EventPage, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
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
	last := ""
	ticker := time.NewTicker(runWaitInterval)
	defer ticker.Stop()
	pending := make([]runProbe, 0, runProbeSlots)
	collect := func(sample runProbe) error {
		delete(inFlight, sample.task.ID)
		if errors.Is(sample.err, transport.ErrExecutable) {
			return sample.err
		}
		if sample.record.ID != "" {
			pending = append(pending, sample)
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
			return page, resultError{error: ctx.Err(), value: page, code: deadlineExit}
		}
		c.startRunProbes(ctx, run, inFlight, probed, &last, samples, &probes)
		select {
		case <-ctx.Done():
		case <-ticker.C:
			clear(probed)
		case sample := <-samples:
			if err := collect(sample); err != nil {
				return runs.EventPage{}, err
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
			if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				return runs.EventPage{}, err
			}
		}
		pending = pending[:0]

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

func (c cli) startRunProbes(ctx context.Context, run *runs.Run, inFlight, probed map[string]bool, last *string, samples chan<- runProbe, probes *sync.WaitGroup) {
	if len(inFlight) >= runProbeSlots {
		return
	}
	ids := slices.Sorted(maps.Keys(run.Tasks))
	// Start at the task after the last launch so a large run gets fair probes.
	start, found := slices.BinarySearch(ids, *last)
	if found {
		start++
	}
	for offset := range ids {
		id := ids[(start+offset)%len(ids)]
		task := run.Tasks[id]
		if inFlight[id] || probed[id] || task.Command != nil || !probeWorker(task) {
			continue
		}
		record, err := recordedTerminal(task)
		if err != nil || record.Status == "exited" || record.Dispatch == sending {
			continue
		}
		inFlight[id], probed[id], *last = true, true, id
		probes.Add(1)
		go func() {
			defer probes.Done()
			c.probeRunWorker(ctx, run.CreatedAt, task, record, samples)
		}()
		if len(inFlight) >= runProbeSlots {
			return
		}
	}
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

func (c cli) probeRunWorker(ctx context.Context, start time.Time, task *runs.Task, previous terminalRecord, samples chan<- runProbe) {
	probe, stop := context.WithTimeout(ctx, runProbeTimeout)
	defer stop()
	inspect := c.terminal.inspectContext
	if inspect == nil {
		inspect = transport.InspectContext
	}
	observed, err := inspect(probe, previous.Terminal, previous.Dispatch == pending)
	err = verifyTerminal(previous.Terminal, observed, err)
	sample := runProbe{task: task, runStart: start}
	switch {
	case errors.Is(err, transport.ErrExecutable):
		sample.err = err
	case probe.Err() != nil:
		// A probe or waiter deadline is local to the observer.
	case err != nil && !errors.Is(err, transport.ErrIdentity):
		// A transient transport failure isn't evidence about the worker.
	case err == nil && olderSequence(previous, observed):
	default:
		sample.record = withObservation(task, previous, observed, err)
		sample.err = err
	}
	select {
	case samples <- sample:
	case <-ctx.Done():
	}
}

func olderSequence(previous terminalRecord, observed transport.Terminal) bool {
	if observed.Status == "exited" {
		return false
	}
	last, lastErr := strconv.ParseUint(previous.Sequence, 10, 64)
	seq, seqErr := strconv.ParseUint(observed.Sequence, 10, 64)
	return lastErr == nil && seqErr == nil && seq < last
}

func applyRunProbes(run *runs.Run, samples []runProbe) error {
	changed := false
	for _, sample := range samples {
		if sample.record.ID == "" || !run.CreatedAt.Equal(sample.runStart) {
			continue
		}
		task := run.Tasks[sample.task.ID]
		if task == nil || !task.UpdatedAt.Equal(sample.task.UpdatedAt) || !sameObservationSnapshot(task, sample.task) {
			continue
		}
		terminal, state, blocker := task.Terminal, task.State, task.Blocker
		staleFrom := task.StaleFrom
		if err := saveTerminalObservation(task, sample.record, sample.err, ""); err != nil {
			return err
		}
		changed = changed || !sameJSON(terminal, task.Terminal) || state != task.State ||
			blocker != task.Blocker || staleFrom != task.StaleFrom
	}
	if !changed {
		return runs.ErrUnchanged
	}
	return nil
}
