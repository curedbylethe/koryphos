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
	"strings"
	"sync"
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
	if _, err := updateTask("run", "worker", func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.ID, record.Name = "term_worker", "worker"
		record.Tab, record.Pane, record.Workspace = "tab", "pane_fixture", "workspace"
		return storeTerminal(task, record)
	}); err != nil {
		t.Fatal(err)
	}
	before := readRunEvents(t)
	tmp := t.TempDir()
	path, marker := filepath.Join(tmp, "cmux"), filepath.Join(tmp, "entered")
	t.Setenv("CMUX_TUI_CLI", path)
	t.Setenv("KORY_EVENT_TEST_MARKER", marker)
	content := "#!/bin/sh\n: > \"$KORY_EVENT_TEST_MARKER\"\nexec /bin/sleep 5\n"
	if err := os.WriteFile(path, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	code, out, stderr := invoke(systemTerminal, "run", "wait", "run", "-timeout", "500ms")
	var page runs.EventPage
	if err := json.Unmarshal([]byte(out), &page); err != nil || code != 124 ||
		time.Since(started) > 2*time.Second || !reflect.DeepEqual(before, page) {
		t.Fatalf("transport deadline = (%d, %s, %q), elapsed %s, decode %v", code, out, stderr, time.Since(started), err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("deadline test did not enter the subprocess: %v", err)
	}
}
