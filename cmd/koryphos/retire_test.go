package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

var testProcess = transport.ProcessIdentity{PID: 123, StartTime: "Tue Dec 29 11:52:29 2026"}

func TestLaunchRecordsProcessIdentity(t *testing.T) {
	for _, process := range []transport.ProcessIdentity{testProcess, {}} {
		name := "recorded"
		if process.PID == 0 {
			name = "unavailable"
		}
		t.Run(name, func(t *testing.T) {
			f := fixture(t, 1)
			f.terminal.start = blockedTestWorker
			f.terminal.process = func(id string) transport.ProcessIdentity {
				if id != workerName("run", "task") {
					t.Fatalf("process lookup for %q", id)
				}
				return process
			}
			checkWorkerResult(t, f.terminal, 3, "task", "dialog", "worker", "start", "run", "task", "-brief", f.brief)
			task := mustTask(t, "task")
			record, err := recordedTerminal(task)
			if err != nil || record.ProcessIdentity != process {
				t.Fatalf("recorded process = %+v, %v", record.ProcessIdentity, err)
			}
			if process.PID == 0 && (strings.Contains(string(task.Terminal), `"pid"`) || strings.Contains(string(task.Terminal), `"process_start"`)) {
				t.Fatalf("unavailable process stored as %s", task.Terminal)
			}
		})
	}
}

func TestRetireEvidence(t *testing.T) {
	const mayStart = "submitted brief may still start. Close the tab and try again after the worker process ends"
	missing := sample{err: transport.ErrTerminalMissing}
	prompt := sample{state: "idle", seq: "11"}
	startup := sample{status: "blocked", kind: "startup/trust", seq: "10"}
	for _, tc := range []struct {
		name, dispatch, stored, refusal            string
		observed                                   sample
		process, gone, psFailed, confirm, usedFlag bool
		wantInspect, wantProcess                   bool
		legacy, wantCompletion                     bool
	}{
		{name: "ledger exit takes precedence", dispatch: sending, stored: "exited", process: true, confirm: true},
		{name: "cmux exit takes precedence", dispatch: sending, observed: sample{status: "exited"}, process: true, wantInspect: true},
		{name: "gone process after closing", dispatch: submitted, observed: missing, process: true, gone: true, wantInspect: true, wantProcess: true},
		{name: "gone process with unclear submission", dispatch: sending, observed: prompt, process: true, gone: true, wantInspect: true, wantProcess: true},
		{name: "prompt with a live process after completion", dispatch: submitted, observed: sample{state: "done", seq: "11"}, process: true, confirm: true, wantInspect: true, wantProcess: true, wantCompletion: true},
		{name: "legacy prompt after ambiguous completion", dispatch: submitted, observed: sample{state: "done", seq: "11"}, wantInspect: true, legacy: true},
		{name: "unchanged submitted baseline", dispatch: submitted, observed: sample{state: "done", seq: "10"}, refusal: mayStart, wantInspect: true},
		{name: "typing acknowledgement after submission", dispatch: submitted, observed: prompt, process: true, confirm: true, refusal: mayStart, wantInspect: true, wantProcess: true},
		{name: "prompt with pending brief", dispatch: pending, observed: prompt, wantInspect: true},
		{name: "startup dialog with pending brief", dispatch: pending, observed: startup, wantInspect: true},
		{name: "startup dialog with a previously submitted brief", dispatch: submitted, observed: startup, refusal: mayStart, wantInspect: true},
		{name: "old ledger explicit confirmation", dispatch: sending, observed: missing, confirm: true, usedFlag: true, wantInspect: true},
		{name: "old ledger needs confirmation", dispatch: submitted, observed: missing, refusal: "-confirm-stopped", wantInspect: true},
		{name: "no recorded terminal confirmed", confirm: true, usedFlag: true},
		{name: "no recorded terminal unconfirmed", refusal: "no recorded terminal"},
		{name: "process outlives terminal", dispatch: submitted, observed: missing, process: true, confirm: true, refusal: "process PID 123 is still alive", wantInspect: true, wantProcess: true},
		{name: "failed process check", dispatch: submitted, observed: missing, process: true, psFailed: true, confirm: true, refusal: "process could not be checked", wantInspect: true, wantProcess: true},
		{name: "working with pending brief", dispatch: pending, observed: sample{state: "working"}, confirm: true, refusal: "still working", wantInspect: true},
		{name: "dialog during a turn", dispatch: submitted, observed: sample{status: "blocked", state: "working", seq: "11", kind: "question"}, refusal: "dialog in the middle of a turn", confirm: true, wantInspect: true},
		{name: "startup dialog with a running turn", dispatch: submitted, observed: sample{status: "blocked", state: "working", seq: "11", kind: "startup/hooks"}, refusal: "dialog in the middle of a turn", wantInspect: true},
		{name: "unclear submission at prompt", dispatch: sending, observed: prompt, confirm: true, refusal: "submission is unconfirmed", wantInspect: true},
		{name: "unverified terminal", dispatch: pending, observed: sample{err: transport.ErrIdentity}, confirm: true, refusal: "cannot verify terminal", wantInspect: true},
		{name: "harness still starting", dispatch: pending, observed: sample{status: "starting"}, confirm: true, refusal: "worker is starting", wantInspect: true},
		{name: "unknown turn at prompt", dispatch: submitted, observed: sample{state: "idle", seq: "9"}, refusal: "turn could not be verified", wantInspect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, 1)
			if _, err := runs.Reserve("run", runs.Reservation{ID: "task", Tree: f.repo, Brief: "work"}); err != nil {
				t.Fatal(err)
			}
			if tc.dispatch != "" {
				if _, err := updateTask("run", "task", func(task *runs.Task) error {
					record := terminalRecord{
						Terminal: transport.Terminal{ID: "term_test", Status: tc.stored},
						Dispatch: tc.dispatch, Turn: notStarted, BaselineState: "done", BaselineSequence: "10",
					}
					if tc.legacy {
						record.BaselineSequence = ""
					}
					if tc.process {
						record.ProcessIdentity = testProcess
					}
					return storeTerminal(task, record)
				}); err != nil {
					t.Fatal(err)
				}
			}
			inspected, checked := false, false
			f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
				inspected = true
				return tc.observed.observe(terminal, pending)
			}
			f.terminal.processGone = func(process transport.ProcessIdentity) (bool, error) {
				checked = true
				if process != testProcess {
					t.Fatalf("checked process %+v", process)
				}
				if tc.psFailed {
					return false, errors.New("ps failed")
				}
				return tc.gone, nil
			}
			before := mustTask(t, "task")
			args := []string{"worker", "retire", "run", "task", "-reason", "release worker"}
			if tc.confirm {
				args = append(args, "-confirm-stopped")
			}
			if tc.refusal == "" {
				mustInvoke(t, f.terminal, args...)
				got := mustTask(t, "task")
				want := "release worker"
				if tc.usedFlag {
					want += " (manager confirmed worker stopped)"
				}
				if got.State != "retired" || got.Blocker != want || !sameJSON(got.Terminal, before.Terminal) || got.Brief != before.Brief {
					t.Fatalf("retired task = %+v", got)
				}
				completion := exportResult(t).Timing.Completion
				if tc.wantCompletion {
					if completion.At.IsZero() || completion.Turn != finished || completion.Source != "terminal" {
						t.Fatalf("retirement lost completion: %+v", completion)
					}
				} else if completion != (runs.TurnObservation{}) {
					t.Fatalf("retirement added ambiguous completion: %+v", completion)
				}
			} else {
				requireCLIError(t, f.terminal, tc.refusal, args...)
				if got := mustTask(t, "task"); !sameSnapshot(got, before) {
					t.Fatalf("refusal changed task: %+v", got)
				}
				if tc.refusal == mayStart {
					if _, err := runs.Reserve("run", runs.Reservation{ID: "next", Tree: f.repo, Brief: "work"}); err == nil || !strings.Contains(err.Error(), `task "task"`) || !strings.Contains(err.Error(), "holds its worktree") {
						t.Fatalf("reservation after refused retirement: %v", err)
					}
				}
			}
			if inspected != tc.wantInspect || checked != tc.wantProcess {
				t.Fatalf("inspect = %t, process = %t; want %t, %t", inspected, checked, tc.wantInspect, tc.wantProcess)
			}
		})
	}
}

func TestWaitRejectsRetiredWorker(t *testing.T) {
	for _, dispatch := range []string{pending, submitted} {
		t.Run(dispatch, func(t *testing.T) {
			var f testFixture
			if dispatch == pending {
				f = fixture(t, 1)
				f.terminal.start = blockedTestWorker
				checkWorkerResult(t, f.terminal, 3, "task", "dialog", "worker", "start", "run", "task", "-brief", f.brief)
				f.terminal.inspect = sample{state: "idle", seq: "11"}.observe
			} else {
				f = submittedFixture(t)
				f.terminal.inspect = sample{state: "done", seq: "11"}.observe
			}
			mustInvoke(t, f.terminal, "worker", "retire", "run", "task", "-reason", "worker stopped")
			before := mustTask(t, "task")
			observe := f.terminal.inspect
			f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
				t.Error("wait inspected a retired worker")
				return observe(terminal, pending)
			}
			requireCLIError(t, f.terminal, `task "task" is retired`, "worker", "wait", "run", "task", "-timeout", "1ns")
			if after := mustTask(t, "task"); !sameSnapshot(after, before) {
				t.Fatalf("wait changed retired worker: %+v", after)
			}
		})
	}
}

func TestWaitRejectsWorkerRetiredWhilePolling(t *testing.T) {
	for _, during := range []string{"observation", "sleep"} {
		t.Run(during, func(t *testing.T) {
			f := submittedFixture(t)
			clock := &fakeClock{}
			clock.install(&f.terminal)
			exited := f.terminal
			exited.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
				terminal.Status = "exited"
				return terminal, nil
			}
			retire := func() {
				mustInvoke(t, exited, "worker", "retire", "run", "task", "-reason", "worker exited")
			}
			if during == "sleep" {
				f.terminal.inspect = sample{state: "working", seq: "11"}.observe
				sleep := f.terminal.sleep
				f.terminal.sleep = func(d time.Duration) { sleep(d); retire() }
			} else {
				f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
					retire()
					return exited.inspect(terminal, pending)
				}
			}
			requireCLIError(t, f.terminal, `task "task" is retired`, "worker", "wait", "run", "task", "-timeout", "5s")
		})
	}
}

func TestReportAfterTerminalCloses(t *testing.T) {
	for _, stage := range []string{"unfinished", "finished", "reported", "reviewed"} {
		t.Run(stage, func(t *testing.T) {
			f := submittedFixture(t)
			f.terminal.inspect = sample{state: "working", seq: "11"}.observe
			if stage != "unfinished" {
				f.terminal.inspect = sample{state: "done", seq: "11"}.observe
				mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
			}
			report := []string{"worker", "report", "run", "task", "-file", f.brief}
			if stage == "reported" || stage == "reviewed" {
				mustInvoke(t, f.terminal, report...)
			}
			if stage == "reviewed" {
				mustInvoke(t, f.terminal, "worker", "review", "run", "task", "-revision", f.revision)
			}
			f.terminal.inspect = sample{err: transport.ErrTerminalMissing}.observe
			mustInvoke(t, f.terminal, "resume", "run")
			switch stage {
			case "unfinished":
				requireCLIError(t, f.terminal, "worker retire", report...)
				requireCLIError(t, f.terminal, "terminal not found", append(report, "-confirm-stopped")...)
				mustInvoke(t, f.terminal, "worker", "retire", "run", "task", "-reason", "tab closed", "-confirm-stopped")
			case "finished", "reported":
				mustInvoke(t, f.terminal, report...)
				if task := mustTask(t, "task"); task.State != "reported" || task.Report == "" {
					t.Fatalf("closed terminal lost report: %+v", task)
				}
				requireCLIError(t, f.terminal, "state reported", "worker", "retire", "run", "task", "-reason", "closed")
			case "reviewed":
				if task := mustTask(t, "task"); task.State != "reviewed" || task.Reviewed != f.revision || task.Report == "" {
					t.Fatalf("closed terminal invalidated review: %+v", task)
				}
				requireCLIError(t, f.terminal, "state reviewed", "worker", "retire", "run", "task", "-reason", "closed")
			}
		})
	}
}

func TestReportAfterTabClosesBeforeTerminalDisappears(t *testing.T) {
	for _, closure := range []string{"closed", "missing"} {
		t.Run(closure, func(t *testing.T) {
			f := fixture(t, 1)
			cmuxSendFixture(t, f, 0)
			terminal := systemTerminal
			(&fakeClock{}).install(&terminal)
			terminal.process = func(string) transport.ProcessIdentity { return testProcess }
			terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return false, nil }
			mustInvoke(t, terminal, "worker", "start", "run", "task", "-brief", f.brief)

			terminal.inspect = sample{state: "done", seq: "2"}.observe
			mustInvoke(t, terminal, "worker", "wait", "run", "task")
			terminal.inspect = transport.Inspect
			t.Setenv("KORY_CLI_TEST_EXIT_WHEN", closure)
			args := []string{"worker", "report", "run", "task", "-file", f.brief}
			before := mustTask(t, "task")
			if code, _, stderr := invoke(terminal, append(args, "-confirm-stopped")...); code != 1 || !strings.Contains(stderr, "terminal not found") {
				t.Errorf("confirming exit after tab closure = (%d, %q)", code, stderr)
			}
			if after := mustTask(t, "task"); !sameSnapshot(after, before) || after.Report != before.Report {
				t.Errorf("exit confirmation changed task: %+v", after)
			}

			code, stdout, stderr := invoke(terminal, args...)
			var output runs.Task
			if err := json.Unmarshal([]byte(stdout), &output); code != 0 || err != nil || stderr != "" {
				t.Fatalf("report after tab closure = (%d, %q, %q)", code, stdout, stderr)
			}
			for _, task := range []*runs.Task{&output, mustTask(t, "task")} {
				record, err := recordedTerminal(task)
				if err != nil || task.State != "reported" || task.Report == "" || record.Status != "unknown" || record.Turn != finished {
					t.Fatalf("closed tab report = %+v, terminal = %+v (%v)", task, record, err)
				}
			}
		})
	}
}

func TestRetireChecksProcessAfterTabCloses(t *testing.T) {
	f := fixture(t, 1)
	cmuxSendFixture(t, f, 0)
	terminal := systemTerminal
	(&fakeClock{}).install(&terminal)
	terminal.process = func(string) transport.ProcessIdentity { return testProcess }
	mustInvoke(t, terminal, "worker", "start", "run", "task", "-brief", f.brief)

	t.Setenv("KORY_CLI_TEST_EXIT_WHEN", "closed")
	calls := 0
	terminal.processGone = func(process transport.ProcessIdentity) (bool, error) {
		if process != testProcess {
			t.Fatalf("checked process %+v", process)
		}
		calls++
		return calls == 2, nil
	}
	before := mustTask(t, "task")
	args := []string{"worker", "retire", "run", "task", "-reason", "closed tab"}
	code, _, stderr := invoke(terminal, append(args, "-confirm-stopped")...)
	if code != 1 || !strings.Contains(stderr, "process PID 123 is still alive") ||
		!strings.Contains(stderr, "cmux can take several seconds to end the process after the tab closes") || !strings.Contains(stderr, "Try again") {
		t.Fatalf("retire with live PID = (%d, %q)", code, stderr)
	}
	if after := mustTask(t, "task"); !sameSnapshot(after, before) {
		t.Fatalf("refusal changed task: %+v", after)
	}
	mustInvoke(t, terminal, args...)
	if task := mustTask(t, "task"); calls != 2 || task.State != "retired" || task.Blocker != "closed tab" {
		t.Fatalf("retry after process ended = %+v, %d process checks", task, calls)
	}
}

func TestRetireAfterInterruptedDispatchStartsReplacement(t *testing.T) {
	f := submittedFixture(t)
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.Dispatch = sending
		record.ProcessIdentity = testProcess
		return storeTerminal(task, record)
	}); err != nil {
		t.Fatal(err)
	}
	f.terminal.inspect = sample{err: transport.ErrTerminalMissing}.observe
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
	mustInvoke(t, f.terminal, "resume", "run")
	mustInvoke(t, f.terminal, "worker", "retire", "run", "task", "-reason", "worker stopped")
	f.terminal.start = blockedTestWorker
	checkWorkerResult(t, f.terminal, 3, "next", "dialog", "worker", "start", "run", "next", "-brief", f.brief, "-replaces", "task")
	task := mustTask(t, "next")
	if task.Replaces != "run/task" || task.Handoff == nil || task.Handoff.Head != f.revision {
		t.Fatalf("replacement lost handoff: %+v", task)
	}
}

func TestConcurrentRetireChecksSnapshot(t *testing.T) {
	f := submittedFixture(t)
	observing, release := make(chan struct{}, 2), make(chan struct{})
	f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		observing <- struct{}{}
		<-release
		return sample{status: "exited"}.observe(terminal, pending)
	}
	type result struct {
		code   int
		stderr string
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			code, _, stderr := invoke(f.terminal, "worker", "retire", "run", "task", "-reason", "closed")
			results <- result{code, stderr}
		}()
	}
	for range 2 {
		select {
		case <-observing:
		case unexpected := <-results:
			close(release)
			t.Fatalf("retire returned before checking terminal: %+v", unexpected)
		}
	}
	close(release)
	a, b := <-results, <-results
	if a.code != 0 {
		a, b = b, a
	}
	if a.code != 0 || b.code != 1 || !strings.Contains(b.stderr, "worker changed while verifying retirement eligibility") {
		t.Fatalf("parallel retire results = %+v, %+v", a, b)
	}
	requireCLIError(t, f.terminal, "state retired", "worker", "retire", "run", "task", "-reason", "again")
	requireCLIError(t, f.terminal, "-reason is required", "worker", "retire", "run", "task", "-reason", " ")
}

func requireCLIError(t *testing.T, terminal terminalAPI, want string, args ...string) {
	t.Helper()
	if code, _, stderr := invoke(terminal, args...); code != 1 || !strings.Contains(stderr, want) {
		t.Fatalf("%v = (%d, %q), want command error containing %q", args, code, stderr, want)
	}
}
