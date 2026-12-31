package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

func addRunWaitWorker(t *testing.T, f testFixture, id string) {
	t.Helper()
	tree := filepath.Join(t.TempDir(), id)
	f.git(t, "worktree", "add", "-b", id, tree)
	_, err := runs.Reserve("run", runs.Reservation{ID: id, Tree: tree, Brief: "secret brief"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = updateTask("run", id, func(task *runs.Task) error {
		task.State = "active"
		return storeTerminal(task, terminalRecord{
			Terminal: transport.Terminal{ID: id, Status: "working", State: "working", Sequence: "11"},
			Dispatch: submitted, Turn: running, BaselineState: "idle", BaselineSequence: "10",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func readRunEvents(t *testing.T, since ...string) runs.EventPage {
	t.Helper()
	args := []string{"run", "events", "run"}
	if len(since) > 0 {
		args = append(args, "-since", since[0])
	}
	terminal := terminalAPI{inspectContext: func(context.Context, transport.Terminal, bool) (transport.Terminal, error) {
		panic("run events probed a terminal")
	}}
	code, out, stderr := invoke(terminal, args...)
	var page runs.EventPage
	if err := json.Unmarshal([]byte(out), &page); err != nil || code != 0 || stderr != "" || page.SchemaVersion != 1 {
		t.Fatalf("run events = (%d, %s, %q), decode %v", code, out, stderr, err)
	}
	return page
}

func configureRunWaitRoutedWorker(t *testing.T, terminal *terminalAPI) {
	t.Helper()
	writeRouteFixture(t, "", "")
	editRouteFixture(t, func(config string) string {
		return strings.ReplaceAll(config, "'read-only'", "'workspace-write'")
	})
	terminal.start = idleTestWorker
	terminal.inspect = echoTerminal
	terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	terminal.process = func(string) transport.ProcessIdentity { return testProcess }
}

func TestRunWaitRoutedExitKeepsWriterOwnership(t *testing.T) {
	for _, entry := range []string{"cli", "direct"} {
		t.Run(entry, func(t *testing.T) {
			f := fixture(t, 3)
			configureRunWaitRoutedWorker(t, &f.terminal)
			launches := 0
			f.terminal.start = func(name, pane, cwd, harness, placement string, argv []string) (transport.Terminal, error) {
				launches++
				return idleTestWorker(name, pane, cwd, harness, placement, argv)
			}
			mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")

			f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
				return sample{status: "exited", state: "ended"}.observe(term, false)
			}
			f.terminal.processGone = func(process transport.ProcessIdentity) (bool, error) {
				if process != testProcess {
					t.Errorf("checked wrong process: %+v", process)
				}
				return false, nil
			}
			waitCLI := func(cursor string) runs.EventPage {
				t.Helper()
				code, out, stderr := invoke(f.terminal, "run", "wait", "run", "-any", "-since", cursor, "-timeout", "2s")
				var page runs.EventPage
				if err := json.Unmarshal([]byte(out), &page); err != nil || code != 0 || stderr != "" {
					t.Fatalf("run wait = (%d, %s, %q), decode %v", code, out, stderr, err)
				}
				return page
			}
			cursor := readRunEvents(t).Cursor
			var page runs.EventPage
			if entry == "cli" {
				page = waitCLI(cursor)
			} else {
				var err error
				page, err = (cli{f.terminal}).waitRun(t.Context(), "run", &cursor, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
			}
			if task := mustTask(t, "task"); task.State != "uncertain" || !strings.Contains(task.Blocker, routeProcessExitUnverified) {
				t.Fatalf("unverified exit = %s, blocker %q", task.State, task.Blocker)
			}
			if code, _, diagnostic := invoke(f.terminal, "worker", "start", "run", "other", "-brief", f.brief); code != 1 ||
				!strings.Contains(diagnostic, `task "task" (uncertain) holds its worktree`) || launches != 1 {
				t.Fatalf("competing writer = %d %q, launches %d", code, diagnostic, launches)
			}

			verified := 0
			f.terminal.processGone = func(process transport.ProcessIdentity) (bool, error) {
				verified++
				return process == testProcess, nil
			}
			page = waitCLI(page.Cursor)
			if verified != 1 {
				t.Fatalf("verified exit made %d process checks, want 1", verified)
			}
			if task := mustTask(t, "task"); task.State != "failed" {
				t.Fatalf("verified exit = %s, blocker %q", task.State, task.Blocker)
			}
			if !slices.ContainsFunc(page.Events, func(event runs.Event) bool {
				return event.Task == "task" && event.Type == "attention" && event.Condition == "worker_failed"
			}) {
				t.Fatalf("verified exit event missing: %+v", page.Events)
			}
		})
	}
}

func TestRunWaitRoutedExitCancelsProcessProbe(t *testing.T) {
	for _, mode := range []string{"deadline", "interrupt", "sibling completion"} {
		t.Run(mode, func(t *testing.T) {
			f := fixture(t, 3)
			configureRunWaitRoutedWorker(t, &f.terminal)
			mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
			before := mustTask(t, "task")
			if before.State != "active" {
				t.Fatalf("routed worker started in state %q, want active", before.State)
			}
			const sibling = "sibling"
			if mode == "sibling completion" {
				addRunWaitWorker(t, f, sibling)
			}
			cursor := readRunEvents(t).Cursor
			entered := make(chan struct{})
			stopped := make(chan error, 1)
			var enterOnce sync.Once
			f.terminal.inspectContext = func(ctx context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
				if term.ID == sibling {
					select {
					case <-entered:
						return sample{state: "done", seq: "12"}.observe(term, false)
					case <-ctx.Done():
						return term, ctx.Err()
					}
				}
				return sample{status: "exited", state: "ended"}.observe(term, false)
			}
			f.terminal.processGoneContext = func(ctx context.Context, process transport.ProcessIdentity) (bool, error) {
				if process != testProcess {
					t.Errorf("checked wrong process: %+v", process)
				}
				enterOnce.Do(func() { close(entered) })
				select {
				case <-ctx.Done():
					stopped <- ctx.Err()
					return false, ctx.Err()
				case <-time.After(500 * time.Millisecond):
					return false, errors.New("process probe was not cancelled")
				}
			}
			wantStop := context.Canceled
			start := time.Now()
			switch mode {
			case "deadline":
				wantStop = context.DeadlineExceeded
				code, _, stderr := invoke(f.terminal, "run", "wait", "run", "-since", cursor, "-timeout", "40ms")
				if code != 124 {
					t.Fatalf("deadline exit = %d, want 124, stderr %q", code, stderr)
				}
			case "interrupt":
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() {
					select {
					case <-entered:
						cancel()
					case <-ctx.Done():
					}
				}()
				_, err := (cli{f.terminal}).waitRun(ctx, "run", &cursor, time.Second)
				var result resultError
				if !errors.As(err, &result) || result.code != 130 || !errors.Is(result.error, context.Canceled) {
					t.Fatalf("interrupted wait = %v, want exit 130 with context cancellation", err)
				}
			case "sibling completion":
				code, out, stderr := invoke(f.terminal, "run", "wait", "run", "-since", cursor, "-timeout", "1s")
				var page runs.EventPage
				if err := json.Unmarshal([]byte(out), &page); err != nil || code != 0 || stderr != "" ||
					!slices.ContainsFunc(page.Events, func(event runs.Event) bool {
						return event.Task == sibling && event.Type == "turn_finished"
					}) {
					t.Fatalf("wait did not return sibling completion: (%d, %s, %q), decode %v", code, out, stderr, err)
				}
			}
			if elapsed := time.Since(start); elapsed >= 350*time.Millisecond {
				t.Fatalf("wait took %s, want under 350ms", elapsed)
			}
			select {
			case err := <-stopped:
				if !errors.Is(err, wantStop) {
					t.Fatalf("process probe stopped with %v, want %v", err, wantStop)
				}
			default:
				t.Fatal("wait returned without cancelling the process probe")
			}
			if after := mustTask(t, "task"); !reflect.DeepEqual(before, after) {
				t.Fatalf("wait changed routed worker from %s to %s, blocker %q", before.State, after.State, after.Blocker)
			}
			if mode == "deadline" {
				if code, _, diagnostic := invoke(f.terminal, "worker", "start", "run", "other", "-brief", f.brief); code != 1 ||
					!strings.Contains(diagnostic, `task "task" (active) holds its worktree`) {
					t.Fatalf("competing writer = %d %q", code, diagnostic)
				}
			}
		})
	}
}

func TestRunWaitPendingResumedExit(t *testing.T) {
	for _, mode := range []string{"direct", "routed"} {
		t.Run(mode, func(t *testing.T) {
			f := fixture(t, 3)
			configureRunWaitRoutedWorker(t, &f.terminal)
			args := []string{"worker", "start", "run", "task", "-brief", f.brief}
			if mode == "routed" {
				args = append(args, "-category", "implementation")
			}
			mustInvoke(t, f.terminal, args...)
			_, err := updateTask("run", "task", func(task *runs.Task) error {
				task.Session = &runs.SessionAffinity{Mode: runs.SessionResumed, SessionID: privateSession}
				entry := task.Attempts[1]
				entry.Evidence.Timing.Delivered = runs.Observation{}
				task.SaveAttempt(1, entry)
				record, err := recordedTerminal(task)
				if err != nil {
					return err
				}
				record.Dispatch, record.Turn = pending, notStarted
				return storeTerminal(task, record)
			})
			if err != nil {
				t.Fatal(err)
			}
			before := mustTask(t, "task")
			if (before.Route != nil) != (mode == "routed") {
				t.Fatalf("unexpected route for %s mode: %+v", mode, before.Route)
			}
			f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, pending bool) (transport.Terminal, error) {
				if !pending {
					t.Error("expected a pending terminal")
				}
				return sample{status: "exited"}.observe(term, pending)
			}
			cursor := readRunEvents(t).Cursor
			for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
				ctx, cancel := context.WithCancel(t.Context())
				timeout, code := time.Second, 130
				if want == context.DeadlineExceeded {
					timeout, code = 100*time.Millisecond, deadlineExit
				}
				var stopped error
				f.terminal.processGoneContext = func(probe context.Context, _ transport.ProcessIdentity) (bool, error) {
					if want == context.Canceled {
						cancel()
					}
					<-probe.Done()
					stopped = probe.Err()
					return false, stopped
				}
				_, err := (cli{f.terminal}).waitRun(ctx, "run", &cursor, timeout)
				cancel()
				var result resultError
				if !errors.As(err, &result) || result.code != code || !errors.Is(result.error, want) ||
					!errors.Is(stopped, want) || !reflect.DeepEqual(before, mustTask(t, "task")) {
					t.Fatalf("wait with %v = %v, process probe stopped with %v", want, err, stopped)
				}
			}
			for _, gone := range []bool{false, true} {
				f.terminal.processGoneContext = func(_ context.Context, process transport.ProcessIdentity) (bool, error) {
					if process != testProcess {
						t.Errorf("checked wrong process: %+v", process)
					}
					return gone, nil
				}
				page, err := (cli{f.terminal}).waitRun(t.Context(), "run", &cursor, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				cursor = page.Cursor
				task := mustTask(t, "task")
				record, err := recordedTerminal(task)
				failedEvent := slices.ContainsFunc(page.Events, func(event runs.Event) bool {
					return event.Task == "task" && event.Type == "attention" && event.Condition == "worker_failed"
				})
				state, invalidation := "uncertain", runs.SessionInvalidation("")
				if gone {
					state, invalidation = "failed", runs.SessionMissing
				}
				if err != nil || record.ExitVerified != gone || task.State != state ||
					task.Session.InvalidatedReason != invalidation || failedEvent != gone {
					t.Fatalf("process gone %t: task %s, session %+v, terminal %+v, events %+v, error %v",
						gone, task.State, task.Session, record, page.Events, err)
				}
			}
		})
	}
}

func TestRunWaitConcurrentObservers(t *testing.T) {
	f := fixture(t, 2)
	addRunWaitWorker(t, f, "first")
	addRunWaitWorker(t, f, "second")
	cursor := readRunEvents(t).Cursor
	gate := make(chan struct{})
	probed := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.terminal.inspectContext = func(ctx context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		select {
		case probed <- struct{}{}:
		case <-ctx.Done():
			return term, ctx.Err()
		}
		select {
		case <-gate:
			return sample{state: "done", seq: "12"}.observe(term, false)
		case <-ctx.Done():
			return term, ctx.Err()
		}
	}

	type observation struct {
		page runs.EventPage
		err  error
	}
	out := make(chan observation, 2)
	var waiters sync.WaitGroup
	for range 2 {
		waiters.Add(1)
		go func() {
			defer waiters.Done()
			page, err := (cli{f.terminal}).waitRun(ctx, "run", &cursor, 5*time.Second)
			out <- observation{page, err}
		}()
	}
	defer func() { cancel(); waiters.Wait() }()
	for range 4 {
		select {
		case <-probed:
		case <-time.After(4 * time.Second):
			t.Fatal("both observers did not probe both workers")
		}
	}
	close(gate)
	for range 2 {
		got := <-out
		if got.err != nil || len(got.page.Events) == 0 || got.page.Events[0].Type != "turn_finished" {
			t.Fatalf("waiter did not receive committed worker completion: %+v", got)
		}
	}
	page := readRunEvents(t, cursor)
	if len(page.Events) == 1 {
		// If scheduling split the two ready samples across poll intervals,
		// continue from the first batch and observe the other completion.
		terminal := f.terminal
		terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
			return sample{state: "done", seq: "12"}.observe(term, false)
		}
		if _, err := (cli{terminal}).waitRun(ctx, "run", &page.Cursor, time.Second); err != nil {
			t.Fatal(err)
		}
		page = readRunEvents(t, cursor)
	}
	if len(page.Events) != 2 || page.Events[0].Task == page.Events[1].Task ||
		page.Events[0].Type != "turn_finished" || page.Events[1].Type != "turn_finished" ||
		page.Events[1].Seq != page.Events[0].Seq+1 || !reflect.DeepEqual(page, readRunEvents(t, cursor)) {
		t.Fatalf("both completions must be available exactly once per cursor: %+v", page)
	}
}

func TestRunWaitAttentionWhileSiblingProbeStalls(t *testing.T) {
	f := fixture(t, 2)
	addRunWaitWorker(t, f, "a-stalled")
	addRunWaitWorker(t, f, "b-question")
	stalled, stopped := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.terminal.inspectContext = func(ctx context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		if term.ID == "a-stalled" {
			once.Do(func() { close(stalled) })
			<-ctx.Done()
			close(stopped)
			return term, ctx.Err()
		}
		select {
		case <-stalled:
			return sample{status: "blocked", state: "working", seq: "12", kind: "question"}.observe(term, false)
		case <-ctx.Done():
			return term, ctx.Err()
		}
	}
	code, out, stderr := invoke(f.terminal, "run", "wait", "run", "-any", "-timeout", "1s")
	var page runs.EventPage
	if err := json.Unmarshal([]byte(out), &page); err != nil || code != 0 || stderr != "" ||
		len(page.Hints) != 1 || page.Hints[0].Task != "b-question" || page.Hints[0].Dialog != "question" {
		t.Fatalf("wait did not return the question while its sibling stalled: (%d, %s, %q)", code, out, stderr)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("sibling probe was not cancelled")
	}
	if got := mustTask(t, "a-stalled"); got.State != "active" {
		t.Fatalf("wait changed ownership of stalled worker: %s", got.State)
	}
}

func TestRunWaitNativeCommandAlongsideWorker(t *testing.T) {
	f := fixture(t, 2)
	addRunWaitWorker(t, f, "worker")
	fifo := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var commandErr error
	go func() {
		defer close(done)
		_, commandErr = runs.ExecuteCommand(ctx, "run", runs.CommandRequest{
			ID: "verify", Tree: f.repo, Revision: f.revision, Authorized: true,
			Args: []string{"/bin/cat", fifo}, Timeout: 5 * time.Second,
		})
	}()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(4 * time.Second)
	var writer int
	for {
		var err error
		writer, err = syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			break
		}
		select {
		case <-done:
			t.Fatalf("command finished before waiting for input: %v", commandErr)
		default:
		}
		if !errors.Is(err, syscall.ENXIO) || time.Now().After(deadline) {
			t.Fatalf("open command gate: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer func() {
		if writer >= 0 {
			_ = syscall.Close(writer)
		}
	}()
	for {
		current, err := runs.Load("run")
		if err != nil {
			t.Fatal(err)
		}
		if current.Tasks["verify"].State == "active" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("command start was not committed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	boot := readRunEvents(t)
	if len(boot.Items) != 0 {
		t.Fatalf("live reservation should not request command recovery: %+v", boot)
	}
	probed := make(chan struct{})
	var once sync.Once
	f.terminal.inspectContext = func(ctx context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		once.Do(func() { close(probed) })
		<-ctx.Done()
		return term, ctx.Err()
	}
	type result struct {
		page runs.EventPage
		err  error
	}
	observed := make(chan result, 1)
	go func() {
		page, err := (cli{f.terminal}).waitRun(ctx, "run", &boot.Cursor, 3*time.Second)
		observed <- result{page, err}
	}()
	select {
	case <-probed:
	case <-time.After(2 * time.Second):
		t.Fatal("worker probe did not start")
	}
	if err := syscall.Close(writer); err != nil {
		t.Fatal(err)
	}
	writer = -1
	got := <-observed
	if got.err != nil || !slices.ContainsFunc(got.page.Events, func(event runs.Event) bool {
		return event.Task == "verify" && event.Type == "command_finalized"
	}) {
		t.Fatalf("wait missed native command finalization: %+v", got)
	}
	<-done
	if commandErr != nil {
		t.Fatal(commandErr)
	}
	f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		return sample{state: "done", seq: "12"}.observe(term, false)
	}
	workerPage, err := (cli{f.terminal}).waitRun(ctx, "run", &got.page.Cursor, time.Second)
	if err != nil || len(workerPage.Events) != 1 || workerPage.Events[0].Type != "turn_finished" {
		t.Fatalf("resumed wait missed worker completion: %+v, %v", workerPage, err)
	}
	if _, err := runs.AcceptCommand("run", "verify", f.revision); err != nil {
		t.Fatal(err)
	}
	accepted := readRunEvents(t, workerPage.Cursor)
	if len(accepted.Events) != 1 || accepted.Events[0].Type != "command_accepted" {
		t.Fatalf("command acceptance page: %+v", accepted)
	}
}

func TestRunEventsReceiptReplayAndStaleSample(t *testing.T) {
	submittedFixture(t)
	start := readRunEvents(t).Cursor
	run, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	task := run.Tasks["task"]
	record, err := recordedTerminal(task)
	if err != nil {
		t.Fatal(err)
	}
	obsolete := record
	obsolete.Status, obsolete.Kind, obsolete.Sequence = "blocked", "question", "12"
	receipt := codexPayload(t, "session", "one", "private response", "secret prompt")
	deliverTurn(t, receipt)
	first := readRunEvents(t, start)
	deliverTurn(t, receipt)
	after, err := runs.Update("run", func(current *runs.Run) error {
		return applyRunProbes(current, []runProbe{{task: task, runStart: run.CreatedAt, record: obsolete}})
	})
	if err != nil {
		t.Fatal(err)
	}
	page := after.EventPage(&start, 10)
	if !reflect.DeepEqual(first, page) || len(page.Events) != 2 ||
		page.Events[0].Type != "turn_finished" || page.Events[1].Type != "response_received" {
		t.Fatalf("receipt replay or stale probe affected page: %+v -> %+v", first, page)
	}
	code, out, stderr := invoke(terminalAPI{}, "run", "events", "run", "-since", start, "-limit", "1")
	if code != 0 || stderr != "" || strings.Contains(out, "private response") || strings.Contains(out, "secret prompt") ||
		strings.Contains(out, run.Repo) {
		t.Fatalf("compact event page: (%d, %s, %q)", code, out, stderr)
	}
	var limited runs.EventPage
	if err := json.Unmarshal([]byte(out), &limited); err != nil || !limited.HasMore || len(limited.Events) != 1 {
		t.Fatalf("limited page: %+v, %v", limited, err)
	}
}

func TestRunWaitDeadlineWhileLockHeld(t *testing.T) {
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	dir, err := runs.Dir("run")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "run.lock"), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	before := readRunEvents(t)
	f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		return sample{state: "done", seq: "12"}.observe(term, false)
	}
	type result struct {
		code        int
		out, stderr string
	}
	done := make(chan result, 1)
	go func() {
		code, out, stderr := invoke(f.terminal, "run", "wait", "run", "-since", before.Cursor, "-timeout", "180ms")
		done <- result{code, out, stderr}
	}()
	select {
	case got := <-done:
		var page runs.EventPage
		if err := json.Unmarshal([]byte(got.out), &page); err != nil || got.code != 124 ||
			!reflect.DeepEqual(page, before) {
			t.Fatalf("deadline result: %+v, decode %v", got, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not respect deadline with run flock held")
	}
	if task := mustTask(t, "worker"); task.State != "active" {
		t.Fatalf("deadline changed worker state: %s", task.State)
	}
}

func TestRunWaitInterrupt(t *testing.T) {
	// Keep the test process safe if its waiter reaches the deadline before the
	// test goroutine can deliver SIGINT.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	before := readRunEvents(t)
	entered, stopped := make(chan struct{}), make(chan struct{})
	f.terminal.inspectContext = func(ctx context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		close(entered)
		<-ctx.Done()
		close(stopped)
		return term, ctx.Err()
	}
	done := make(chan int, 1)
	go func() {
		code, _, _ := invoke(f.terminal, "run", "wait", "run", "-any", "-timeout", "3s")
		done <- code
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("wait did not enter probe")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 130 {
			t.Fatalf("interrupted wait exit = %d, want 130", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("interrupt did not cancel run wait")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("interrupt did not cancel terminal probe")
	}
	if after := readRunEvents(t); !reflect.DeepEqual(after, before) {
		t.Fatalf("interrupt altered ledger view: %+v -> %+v", before, after)
	}
}

func TestRunWaitDeadlineWithContextTransport(t *testing.T) {
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	configureRunWaitTerminal(t, "worker", "11")
	before := readRunEvents(t)
	dir, err := runs.Dir("run")
	if err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(dir, "run.json")
	beforeLedger := readTestFile(t, ledger)
	tmp := t.TempDir()
	path, marker := filepath.Join(tmp, "cmux"), filepath.Join(tmp, "entered")
	t.Setenv("CMUX_TUI_CLI", path)
	t.Setenv("KORY_EVENT_TEST_MARKER", marker)
	content := "#!/bin/sh\n: > \"$KORY_EVENT_TEST_MARKER\"\nexec /bin/sleep 5\n"
	if err := os.WriteFile(path, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
	api := systemTerminal
	probeErr := make(chan error, 1)
	api.inspectContext = func(ctx context.Context, term transport.Terminal, pending bool) (transport.Terminal, error) {
		observed, err := transport.InspectContext(ctx, term, pending)
		select {
		case probeErr <- err:
		default:
		}
		return observed, err
	}

	// Expire the wait once the real transport child is running.
	parent, stop := context.WithCancel(t.Context())
	deadline, expire := context.WithCancelCause(parent)
	done := make(chan struct{})
	var page runs.EventPage
	var waitErr error
	go func() {
		defer close(done)
		// Give startup and cancellation watchdogs precedence over probe expiry.
		page, waitErr = (cli{api}).waitRunUntil(parent, deadline, "run", nil, 10*time.Second)
	}()
	defer func() {
		stop()
		<-done
	}()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	startup := time.NewTimer(5 * time.Second)
	defer startup.Stop()
	for {
		if _, statErr := os.Stat(marker); statErr == nil {
			break
		} else if !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal(statErr)
		}
		select {
		case <-ticker.C:
		case <-done:
			t.Fatalf("wait returned before entering transport: %v", waitErr)
		case <-startup.C:
			t.Fatal("transport subprocess did not start")
		}
	}
	expire(context.DeadlineExceeded)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("wait did not return after the transport deadline")
	}
	var result resultError
	if !errors.As(waitErr, &result) || result.code != deadlineExit ||
		!errors.Is(result.error, context.DeadlineExceeded) || !reflect.DeepEqual(before, page) {
		t.Fatalf("transport deadline = (%+v, %v)", page, waitErr)
	}
	if !slices.Equal(beforeLedger, readTestFile(t, ledger)) {
		t.Fatal("transport deadline rewrote the ledger")
	}
	// The probe's own deadline must not be what stopped the subprocess.
	select {
	case err := <-probeErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("transport did not observe wait cancellation: %v", err)
		}
	default:
		t.Fatal("wait returned before the transport probe finished")
	}
}

func TestRunEventsIDLessClaudeReceipt(t *testing.T) {
	f := fixture(t, 2)
	addRunWaitWorker(t, f, "claude")
	addRunWaitWorker(t, f, "sibling")
	start := readRunEvents(t).Cursor
	deliver := func(text string) {
		t.Helper()
		payload, err := json.Marshal(map[string]string{
			"hook_event_name": "Stop", "session_id": "session", "last_assistant_message": text,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := receiveTurn([]string{os.Getenv("XDG_STATE_HOME"), "run", "claude"}, strings.NewReader(string(payload))); err != nil {
			t.Fatal(err)
		}
	}
	deliver("first")
	first := readRunEvents(t, start)
	if len(first.Events) != 2 || first.Events[1].Type != "response_received" {
		t.Fatalf("first receipt: %+v", first.Events)
	}
	if _, err := updateTask("run", "sibling", func(task *runs.Task) error {
		task.State = "blocked"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deliver("first")
	replayed := readRunEvents(t, first.Cursor)
	if len(replayed.Events) != 1 || replayed.Events[0].Task != "sibling" || replayed.Events[0].Type != "blocked" {
		t.Errorf("unchanged or replayed receipt emitted an event: %+v", replayed.Events)
	}
	deliver("other") // Same size, different content.
	changed := readRunEvents(t, replayed.Cursor)
	if len(changed.Events) != 1 || changed.Events[0].Type != "response_received" || changed.Events[0].Task != "claude" {
		t.Fatalf("distinct ID-less receipt: %+v", changed.Events)
	}
}

func TestRunWaitPreservesReceiptCompletion(t *testing.T) {
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	if err := receiveTurn([]string{os.Getenv("XDG_STATE_HOME"), "run", "worker"}, strings.NewReader(
		`{"hook_event_name":"Stop","session_id":"session","last_assistant_message":"done"}`,
	)); err != nil {
		t.Fatal(err)
	}
	cursor := readRunEvents(t).Cursor
	var probed atomic.Bool
	f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		probed.Store(true)
		return sample{state: "working", seq: "11"}.observe(term, false)
	}
	code, _, stderr := invoke(f.terminal, "run", "wait", "run", "-since", cursor, "-timeout", "120ms")
	record, err := recordedTerminal(mustTask(t, "worker"))
	if !probed.Load() || err != nil || record.Turn != finished || code != 124 {
		t.Errorf("unchanged working sample after receipt: probed=%t turn=%q error=%v exit=%d stderr=%s",
			probed.Load(), record.Turn, err, code, stderr)
	}
	f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		return sample{state: "done", seq: "12"}.observe(term, false)
	}
	code, _, stderr = invoke(f.terminal, "run", "wait", "run", "-since", cursor, "-timeout", "120ms")
	if page := readRunEvents(t, cursor); code != 0 || len(page.Events) != 1 || page.Events[0].Type != "ready_to_report" {
		t.Fatalf("completion should only make the response reportable: exit=%d stderr=%s events=%+v", code, stderr, page.Events)
	}
}

func TestWorkerObserversRejectSequenceRegressionAfterReceipt(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "working", seq: "20"}.observe
	mustInvoke(t, f.terminal, "resume", "run")
	deliverTurn(t, codexPayload(t, "session", "one", "answer", "secret prompt"))
	cursor := readRunEvents(t).Cursor
	f.terminal.inspect = sample{state: "working", seq: "15"}.observe
	f.terminal.read = func(transport.Terminal) (string, error) { return "", nil }
	for _, args := range [][]string{
		{"resume", "run"},
		{"worker", "inspect", "run", "task"},
		{"worker", "wait", "run", "task", "-timeout", "100ms"},
	} {
		if _, err := updateTask("run", "task", func(task *runs.Task) error {
			record, err := recordedTerminal(task)
			if err != nil {
				return err
			}
			record.Sequence = "20"
			return storeTerminal(task, record)
		}); err != nil {
			t.Fatal(err)
		}
		mustInvoke(t, f.terminal, args...)
		record, err := recordedTerminal(mustTask(t, "task"))
		if err != nil || record.Sequence != "20" || record.Turn != finished {
			t.Errorf("%v regressed observation: %+v, %v", args, record, err)
		}
	}
	f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		return sample{state: "working", seq: "20"}.observe(term, false)
	}
	code, _, stderr := invoke(f.terminal, "run", "wait", "run", "-since", cursor, "-timeout", "100ms")
	record, err := recordedTerminal(mustTask(t, "task"))
	if err != nil || record.Sequence != "20" || record.Turn != finished || code != 124 {
		t.Errorf("run wait regressed completion: %+v, %v, exit=%d, stderr=%q", record, err, code, stderr)
	}
}

func TestObserveStaleWorkerEligibility(t *testing.T) {
	for _, action := range []string{"retire", "report", "send"} {
		t.Run(action, func(t *testing.T) {
			f := submittedFixture(t)
			if _, err := updateTask("run", "task", func(task *runs.Task) error {
				record, err := recordedTerminal(task)
				if err != nil {
					return err
				}
				record.Status, record.State, record.Sequence, record.Turn = "idle", "done", "20", finished
				record.ProcessIdentity = testProcess
				return storeTerminal(task, record)
			}); err != nil {
				t.Fatal(err)
			}
			before := mustTask(t, "task")
			f.terminal.inspect = sample{state: "working", seq: "15"}.observe
			f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return false, nil }
			args := []string{"worker", action, "run", "task"}
			switch action {
			case "retire":
				args = append(args, "-reason", "replacement")
			case "report":
				args = append(args, "-file", f.brief)
			case "send":
				args = append(args, "-next", "2", "-brief", nextBrief(t, f.brief, 2))
			}
			code, _, stderr := invoke(f.terminal, args...)
			if after := mustTask(t, "task"); code != 1 || !reflect.DeepEqual(before, after) {
				t.Fatalf("stale observation = exit %d, stderr %q, task state/attempt %s/%d -> %s/%d",
					code, stderr, before.State, before.Attempt, after.State, after.Attempt)
			}
			if action == "retire" {
				f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
				mustInvoke(t, f.terminal, args...)
				if got := mustTask(t, "task").State; got != "retired" {
					t.Fatalf("verified process exit left task %s", got)
				}
			}
		})
	}
}

func TestRunEventsReceiptReplayAfterInterruption(t *testing.T) {
	f := submittedFixture(t)
	receipt := codexPayload(t, "session", "one", "answer", "secret prompt")
	deliverTurn(t, receipt)
	f.terminal.inspect = sample{state: "working", seq: "13"}.observe
	mustInvoke(t, f.terminal, "resume", "run")
	for _, observation := range []struct {
		sample sample
		turn   string
	}{
		{sample{state: "idle", seq: "14"}, ended},
		{sample{state: "working", seq: "15"}, running},
	} {
		f.terminal.inspect = observation.sample.observe
		mustInvoke(t, f.terminal, "resume", "run")
		assertStoredTurn(t, observation.turn)
		before := mustTask(t, "task")
		cursor := readRunEvents(t).Cursor
		deliverTurn(t, receipt)
		if after := mustTask(t, "task"); !reflect.DeepEqual(before, after) {
			t.Errorf("replay changed %s worker: terminal %s -> %s", observation.turn, before.Terminal, after.Terminal)
		}
		if page := readRunEvents(t, cursor); len(page.Events) != 0 {
			t.Errorf("replay emitted events after %s: %+v", observation.turn, page.Events)
		}
	}
}

func TestRunWaitRetainsSequenceAcrossMissingRoot(t *testing.T) {
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	configureRunWaitTerminal(t, "worker", "20")
	path := filepath.Join(t.TempDir(), "cmux")
	t.Setenv("CMUX_TUI_CLI", path)
	writeRunWaitCMUX(t, path, "[]")
	record, err := recordedTerminal(mustTask(t, "worker"))
	if err != nil {
		t.Fatal(err)
	}
	if sample, err := transport.Inspect(record.Terminal, false); err != nil || sample.Status != "starting" || sample.Sequence != "" {
		t.Fatalf("missing-root fixture: %+v, %v", sample, err)
	}
	cursor := readRunEvents(t).Cursor
	code, _, stderr := invoke(systemTerminal, "run", "wait", "run", "-since", cursor, "-timeout", "1s")
	if code != 0 {
		t.Fatalf("incomplete sample should publish attention, exit=%d stderr=%s", code, stderr)
	}
	incomplete, err := recordedTerminal(mustTask(t, "worker"))
	if err != nil || incomplete.Sequence != "20" {
		t.Errorf("last verified sequence was lost: %+v, %v", incomplete, err)
	}
	cursor = readRunEvents(t).Cursor
	writeRunWaitCMUX(t, path, `[{"app":"codex","state":"done","updated_seq":"15"}]`)
	code, _, stderr = invoke(systemTerminal, "run", "wait", "run", "-since", cursor, "-timeout", "250ms")
	if page := readRunEvents(t, cursor); code != 124 || len(page.Events) != 0 {
		t.Fatalf("older completion escaped sequence guard: exit=%d stderr=%s events=%+v", code, stderr, page.Events)
	}
}

func TestRunWaitWakesOnReadyToSend(t *testing.T) {
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	if _, err := updateTask("run", "worker", func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.Dispatch, record.Status, record.Turn = pending, "starting", notStarted
		return storeTerminal(task, record)
	}); err != nil {
		t.Fatal(err)
	}
	cursor := readRunEvents(t).Cursor
	f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		return sample{state: "idle", seq: "12"}.observe(term, false)
	}
	page, err := (cli{f.terminal}).waitRun(t.Context(), "run", &cursor, 200*time.Millisecond)
	if err != nil || len(page.Events) != 1 || page.Events[0].Type != "ready_to_send" {
		t.Fatalf("pending worker did not wake incremental wait: events=%+v, err=%v", page.Events, err)
	}
}

func TestRunEventsArchiveCompletionBeforeFollowUp(t *testing.T) {
	for _, state := range []string{"active", "blocked", "uncertain"} {
		t.Run(state, func(t *testing.T) {
			f := submittedFixture(t)
			record, err := recordedTerminal(mustTask(t, "task"))
			if err != nil {
				t.Fatal(err)
			}
			record.Status, record.State, record.Sequence, record.Turn = "working", "working", "11", running
			if _, err := updateTask("run", "task", func(task *runs.Task) error {
				task.State = state
				if state == "blocked" {
					record.Status, record.Kind = "blocked", "question"
				}
				return storeTerminal(task, record)
			}); err != nil {
				t.Fatal(err)
			}
			cursor := readRunEvents(t).Cursor
			f.terminal.inspect = sample{state: "done", seq: "12"}.observe
			mustInvoke(t, f.terminal, "worker", "send", "run", "task", "-next", "2", "-brief", nextBrief(t, f.brief, 2))
			page := readRunEvents(t, cursor)
			if len(page.Events) < 2 || page.Events[0].Type != "turn_finished" || page.Events[0].Attempt != 1 ||
				page.Events[0].Outcome != "finished" || page.Events[1].Type != "reserved" || page.Events[1].Attempt != 2 ||
				page.Events[1].Condition != "ready_to_send" {
				t.Fatalf("completion must precede follow-up reservation: %+v", page.Events)
			}
			if slices.ContainsFunc(page.Events[2:], func(event runs.Event) bool {
				return event.Type == "turn_finished" || event.Condition == "ready_to_send" ||
					(event.Type == "unblocked" && event.At.Equal(page.Events[1].At))
			}) {
				t.Fatalf("follow-up published a duplicate milestone: %+v", page.Events)
			}
		})
	}
}

func TestRunWaitPublishesProbeBeforeShortDeadline(t *testing.T) {
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	cursor := readRunEvents(t).Cursor
	f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		return sample{state: "done", seq: "12"}.observe(term, false)
	}
	page, err := (cli{f.terminal}).waitRun(t.Context(), "run", &cursor, 40*time.Millisecond)
	if err != nil || len(page.Events) != 1 || page.Events[0].Type != "turn_finished" {
		t.Fatalf("prompt completion probe missed the deadline: events=%+v, err=%v", page.Events, err)
	}
}

func TestRunWaitRetriesCompletedProbeAfterLockTimeout(t *testing.T) {
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	dir, err := runs.Dir("run")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "run.lock"), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	cursor := readRunEvents(t).Cursor
	probed := make(chan struct{}, 1)
	var attempts atomic.Int32
	f.terminal.inspectContext = func(ctx context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		if attempts.Add(1) == 1 {
			probed <- struct{}{}
			return sample{state: "done", seq: "12"}.observe(term, false)
		}
		<-ctx.Done()
		return term, ctx.Err()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-probed:
			time.Sleep(2 * runWaitInterval / 3)
			_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		case <-time.After(time.Second):
		}
	}()
	page, err := (cli{f.terminal}).waitRun(t.Context(), "run", &cursor, 250*time.Millisecond)
	<-done
	if err != nil || len(page.Events) != 1 || page.Events[0].Type != "turn_finished" {
		t.Fatalf("completed probe was lost during lock contention: events=%+v, err=%v", page.Events, err)
	}
}

func TestRunWaitReportsPermanentProbeFailure(t *testing.T) {
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	configureRunWaitTerminal(t, "worker", "11")
	missing := filepath.Join(t.TempDir(), "missing-cmux")
	broken := filepath.Join(t.TempDir(), "broken-cmux")
	if err := os.WriteFile(broken, []byte("#!/nonexistent-interpreter\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{missing, broken} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Setenv("CMUX_TUI_CLI", path)
			code, _, stderr := invoke(systemTerminal, "run", "wait", "run", "-timeout", "150ms")
			if code != 1 || !strings.Contains(stderr, path) {
				t.Fatalf("executable failure = exit %d, stderr %q", code, stderr)
			}
		})
	}
	t.Run("invalid JSON", func(t *testing.T) {
		t.Setenv("CMUX_TUI_CLI", "/bin/echo")
		var attempts atomic.Int32
		api := systemTerminal
		api.inspectContext = func(ctx context.Context, term transport.Terminal, pending bool) (transport.Terminal, error) {
			attempts.Add(1)
			return transport.InspectContext(ctx, term, pending)
		}
		code, _, stderr := invoke(api, "run", "wait", "run", "-timeout", "500ms")
		if code != 1 || attempts.Load() != 1 || !strings.Contains(stderr, "decode cmux") {
			t.Fatalf("protocol failure = exit %d, attempts %d, stderr %q", code, attempts.Load(), stderr)
		}
	})
	t.Run("null terminal show", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "null-cmux")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n[ \"$4\" = show ] || exit 2\nprintf 'null\\n'\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CMUX_TUI_CLI", path)
		before := mustTask(t, "worker")
		code, _, stderr := invoke(systemTerminal, "run", "wait", "run", "-timeout", "500ms")
		if after := mustTask(t, "worker"); code != 1 || !strings.Contains(stderr, "null") || !reflect.DeepEqual(before, after) {
			t.Fatalf("null terminal show = exit %d, stderr %q, task state %s -> %s",
				code, stderr, before.State, after.State)
		}
	})
}

func TestRunWaitBoundsTransientProbeRetries(t *testing.T) {
	f := fixture(t, 2)
	addRunWaitWorker(t, f, "a-flaky")
	addRunWaitWorker(t, f, "b-healthy")
	var attempts atomic.Int32
	f.terminal.inspectContext = func(ctx context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		if term.ID == "a-flaky" {
			attempts.Add(1)
			return term, errors.New("temporary socket failure")
		}
		select {
		case <-ctx.Done():
			return term, ctx.Err()
		case <-time.After(350 * time.Millisecond):
			return sample{state: "done", seq: "12"}.observe(term, false)
		}
	}
	page, err := (cli{f.terminal}).waitRun(t.Context(), "run", nil, time.Second)
	if err != nil || len(page.Events) != 1 || page.Events[0].Task != "b-healthy" {
		t.Fatalf("transient failure stalled sibling: events=%+v, err=%v", page.Events, err)
	}
	if count := attempts.Load(); count != 3 {
		t.Fatalf("expected paced retries during sibling probe, got %d", count)
	}
}

func TestRunWaitReportsExhaustedTransportRetries(t *testing.T) {
	f := fixture(t, 1)
	addRunWaitWorker(t, f, "worker")
	var attempts atomic.Int32
	f.terminal.inspectContext = func(_ context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		attempts.Add(1)
		return term, errors.New("temporary socket failure")
	}
	code, _, stderr := invoke(f.terminal, "run", "wait", "run", "-timeout", "500ms")
	if code != 1 || attempts.Load() != 3 || !strings.Contains(stderr, "temporary socket failure") {
		t.Fatalf("exhausted transport retries = exit %d, attempts %d, stderr %q", code, attempts.Load(), stderr)
	}
}

func TestRunWaitJoinsCancelledProbes(t *testing.T) {
	f := fixture(t, 2)
	addRunWaitWorker(t, f, "a-stalled")
	addRunWaitWorker(t, f, "b-healthy")
	started, stopped := make(chan struct{}), make(chan struct{})
	f.terminal.inspectContext = func(ctx context.Context, term transport.Terminal, _ bool) (transport.Terminal, error) {
		if term.ID == "a-stalled" {
			close(started)
			<-ctx.Done()
			time.Sleep(25 * time.Millisecond) // Model cleanup after cancellation.
			close(stopped)
			return term, ctx.Err()
		}
		<-started
		return sample{state: "done", seq: "12"}.observe(term, false)
	}
	if _, err := (cli{f.terminal}).waitRun(t.Context(), "run", nil, time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("run wait returned before the cancelled probe finished")
	}
}

func TestRunWaitCLIReapsSiblingProbe(t *testing.T) {
	f := fixture(t, 2)
	addRunWaitWorker(t, f, "stalled")
	addRunWaitWorker(t, f, "worker")
	configureRunWaitTerminal(t, "stalled", "11")
	configureRunWaitTerminal(t, "worker", "11")
	tmp := t.TempDir()
	path, marker := filepath.Join(tmp, "cmux"), filepath.Join(tmp, "probe.pid")
	t.Setenv("CMUX_TUI_CLI", path)
	t.Setenv("KORY_EVENT_TEST_MARKER", marker)
	writeRunWaitCMUX(t, path, `[{"app":"codex","state":"done","updated_seq":"12"}]`)
	cmd := turnProcess(t, "run", "wait", "run", "-timeout", "3s")
	out, err := cmd.CombinedOutput()
	data, readErr := os.ReadFile(marker)
	if readErr != nil {
		t.Fatalf("probe did not start: %v, CLI output %s (%v)", readErr, out, err)
	}
	pid, pidErr := strconv.Atoi(strings.TrimSpace(string(data)))
	if pidErr != nil || pid <= 1 {
		t.Fatalf("invalid probe PID %q", data)
	}
	if probeErr := syscall.Kill(pid, 0); !errors.Is(probeErr, syscall.ESRCH) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Errorf("probe PID %d still existed at CLI exit: %v", pid, probeErr)
	}
	var page runs.EventPage
	if err != nil || json.Unmarshal(out, &page) != nil || len(page.Events) != 1 ||
		page.Events[0].Task != "worker" || page.Events[0].Type != "turn_finished" {
		t.Fatalf("CLI failed to observe healthy worker: %s (%v)", out, err)
	}
}

func configureRunWaitTerminal(t *testing.T, id, seq string) {
	t.Helper()
	if _, err := updateTask("run", id, func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.ID, record.Name, record.Sequence = "term_"+id, id, seq
		record.Tab, record.Pane, record.Workspace = "tab_"+id, "pane_fixture", "workspace"
		return storeTerminal(task, record)
	}); err != nil {
		t.Fatal(err)
	}
}

func writeRunWaitCMUX(t *testing.T, path, status string) {
	t.Helper()
	content := `#!/bin/sh
case "$3 $4" in
  'term_stalled show')
    printf '%s\n' "$$" > "$KORY_EVENT_TEST_MARKER"
    exec /bin/sleep 10 ;;
  'term_worker show')
    if [ -n "$KORY_EVENT_TEST_MARKER" ]; then
      while [ ! -s "$KORY_EVENT_TEST_MARKER" ]; do /bin/sleep 0.01; done
    fi
    printf '%s\n' '{"id":"term_worker","tab_id":"tab_worker","running":true}' ;;
  'list --agents')
    printf '%s\n' '[{"terminal":"term_worker","tab_id":"tab_worker","pane_id":"pane_fixture","workspace_id":"workspace","harness":"codex","name":"worker"}]' ;;
  'term_worker status')
    printf '%s\n' '` + status + `' ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(path, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
}
