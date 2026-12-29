package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

func TestRecordLaunchPreservesSocketDiagnostic(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	dir, err := runs.Dir("run")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ledger, err := json.Marshal(runs.Run{
		ID: "run", Repo: root, Limit: 1,
		Tasks: map[string]*runs.Task{"task": {ID: "task", State: "reserved"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.json"), ledger, 0600); err != nil {
		t.Fatal(err)
	}

	launchErr := errors.New("exit status 1: socket.unavailable: connection refused")
	terminal := transport.Terminal{Name: "worker", Status: "starting"}
	if _, err := (cli{}).recordLaunch("run", "task", terminal, launchErr); err != nil {
		t.Fatal(err)
	}
	task := mustTask(t, "task")
	if task.State != "uncertain" || !strings.Contains(task.Blocker, "socket.unavailable") ||
		!strings.Contains(task.Blocker, "connection refused") {
		t.Fatalf("saved task = %+v, want uncertain with cmux socket code and message", task)
	}
}

func TestDispatchReadinessAndRefusals(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refuse    bool
		wantCode  int
		wantSends int
	}{
		{"delayed readiness and retry", false, 0, 2},
		{"refused until deadline", true, 124, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, 1)
			begin := time.Unix(1, 0)
			clock := &fakeClock{time: begin}
			clock.install(&f.terminal)
			f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
				return transport.Terminal{ID: "terminal", Status: "idle"}, nil
			}
			var checks []time.Duration
			f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
				checks = append(checks, clock.time.Sub(begin))
				if !pending {
					t.Fatal("dispatch polled a terminal without a pending brief")
				}
				record, err := recordedTerminal(mustTask(t, "task"))
				if err != nil || record.Dispatch != "pending" || record.Turn != "not_started" ||
					record.BaselineSequence != "" {
					t.Fatalf("readiness check before durable pending state: %+v, %v", record, err)
				}
				switch len(checks) {
				case 1:
					terminal.Status, terminal.State, terminal.Sequence = "starting", "", ""
				case 2:
					terminal.Status, terminal.State, terminal.Sequence = "working", "working", "2"
				default:
					terminal.Status, terminal.State, terminal.Sequence = "idle", "done", "3"
				}
				return terminal, nil
			}
			sends := 0
			f.terminal.send = func(terminal transport.Terminal, text string, remaining time.Duration) (transport.Terminal, error) {
				sends++
				record, err := recordedTerminal(mustTask(t, "task"))
				if err != nil || record.Dispatch != "sending" || record.BaselineSequence != "3" ||
					record.BaselineState != "done" || remaining != readinessTimeout-clock.time.Sub(begin) ||
					text != "secret prompt\n" {
					t.Fatalf("bad submission at %v: %+v, %v, %q, %v", clock.time, record, err, text, remaining)
				}
				if tc.refuse {
					// Leave time for one more retry after the first refusal.
					if sends == 1 {
						clock.time = begin.Add(readinessTimeout - time.Second)
					} else {
						clock.time = begin.Add(readinessTimeout)
					}
					return terminal, transport.ErrNotSent
				}
				if sends == 1 {
					return terminal, transport.ErrNotSent
				}
				return terminal, nil
			}
			args := []string{"worker", "start", "run", "task", "-brief", f.brief}
			if tc.wantCode == 0 {
				mustInvoke(t, f.terminal, args...)
			} else {
				checkWorkerResult(t, f.terminal, tc.wantCode, "task", "brief is pending", args...)
			}
			if sends != tc.wantSends || !slices.Equal(checks[:3], []time.Duration{0, 500 * time.Millisecond, time.Second}) {
				t.Fatalf("observations at %v, sends %d", checks, sends)
			}
			record, err := recordedTerminal(mustTask(t, "task"))
			if err != nil || record.Turn != "not_started" {
				t.Fatalf("unexpected delivery result %+v, %v", record, err)
			}
			if tc.refuse {
				if elapsed := clock.time.Sub(begin); elapsed != readinessTimeout || record.Dispatch != "pending" ||
					record.BaselineSequence != "" {
					t.Fatalf("deadline result at %v: %+v", elapsed, record)
				}
			} else if record.Dispatch != "submitted" || len(checks) != 4 {
				t.Fatalf("successful dispatch observed the turn: %+v, checks at %v", record, checks)
			}
		})
	}
}

func TestWaitPolling(t *testing.T) {
	working := sample{state: "working", seq: "11"}
	done := sample{state: "done", seq: "12"}
	lostQuery := sample{err: errors.New("socket busy")}
	for _, tc := range []struct {
		name, timeout, reason, turn string
		samples                     []sample
		checks                      []time.Duration
		code                        int
	}{
		{"early transport answer", "10m", "", "finished", []sample{working, working, done}, []time.Duration{0, time.Second, 2 * time.Second}, 0},
		{"real expiry", "1500ms", "Run worker wait to keep checking the turn", "running", []sample{working, working, working}, []time.Duration{0, time.Second, 1500 * time.Millisecond}, 124},
		{"completion at deadline", "1500ms", "", "finished", []sample{working, working, done}, []time.Duration{0, time.Second, 1500 * time.Millisecond}, 0},
		{"one lost query", "10m", "", "finished", []sample{lostQuery, working, done}, []time.Duration{0, time.Second, 2 * time.Second}, 0},
		{"two lost queries", "10m", "", "finished", []sample{lostQuery, lostQuery, done}, []time.Duration{0, time.Second, 2 * time.Second}, 0},
		{"repeated failures", "10m", "socket busy", "not_started", []sample{lostQuery, lostQuery, lostQuery}, []time.Duration{0, time.Second, 2 * time.Second}, 3},
		{"terminal lost", "10m", "identity", "not_started", []sample{{err: transport.ErrIdentity}}, []time.Duration{0}, 3},
		{"terminal exited", "10m", "terminal exited", "ended", []sample{{status: "exited"}}, []time.Duration{0}, 3},
		{"question while working", "10m", "question", "running", []sample{{status: "blocked", state: "working", seq: "11", kind: "question"}}, []time.Duration{0}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := submittedFixture(t)
			begin := time.Unix(1, 0)
			clock := &fakeClock{time: begin}
			clock.install(&f.terminal)
			var checks []time.Duration
			f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
				if pending || len(checks) >= len(tc.samples) {
					t.Fatalf("unexpected query %d, pending %v", len(checks)+1, pending)
				}
				next := tc.samples[len(checks)]
				checks = append(checks, clock.time.Sub(begin))
				return next.observe(terminal, pending)
			}
			args := []string{"worker", "wait", "run", "task", "-timeout", tc.timeout}
			if tc.code == 0 {
				mustInvoke(t, f.terminal, args...)
			} else {
				checkWorkerResult(t, f.terminal, tc.code, "task", tc.reason, args...)
			}
			record, err := recordedTerminal(mustTask(t, "task"))
			if err != nil || record.Turn != tc.turn || !slices.Equal(checks, tc.checks) {
				t.Fatalf("wait result %+v (%v), observations at %v, want %s and %v", record, err, checks, tc.turn, tc.checks)
			}
		})
	}
}

func TestWaitUsesLedgerWhenFinalQueryFails(t *testing.T) {
	working := sample{state: "working", seq: "11"}
	for _, tc := range []struct {
		name, turn, reason string
		observation        sample
		code               int
	}{
		{"finished", finished, "", sample{state: "done", seq: "12"}, 0},
		{"ended", ended, "without completion", sample{state: "idle", seq: "12"}, 3},
		{"blocked", running, "permission", sample{status: "blocked", state: "working", seq: "12", kind: "permission"}, 3},
		{"running", running, "deadline passed", working, 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := submittedFixture(t)
			parallel := f.terminal
			parallel.inspect = tc.observation.observe
			checks := 0
			f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
				checks++
				if checks == 1 {
					return working.observe(terminal, pending)
				}
				if checks == 2 {
					mustInvoke(t, parallel, "resume", "run")
				}
				return terminal, errors.New("socket busy")
			}
			args := []string{"worker", "wait", "run", "task", "-timeout", "500ms"}
			if tc.code == 0 {
				mustInvoke(t, f.terminal, args...)
				if task := mustTask(t, "task"); task.Blocker != "" {
					t.Fatalf("finished task blocker = %q", task.Blocker)
				}
			} else {
				checkWorkerResult(t, f.terminal, tc.code, "task", tc.reason, args...)
			}
			assertStoredTurn(t, tc.turn)
			if tc.code != 124 && checks != 2 {
				t.Fatalf("wait queried %d times after a saved outcome", checks)
			}
		})
	}
}

func TestWaitKeepsRunningAfterDialogAndFailedFinalQuery(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{status: "blocked", state: "working", seq: "11", kind: "permission"}.observe
	checkWorkerResult(t, f.terminal, 3, "task", "permission", "worker", "wait", "run", "task")

	checks := 0
	f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		checks++
		if checks == 1 {
			return (sample{state: "working", seq: "12"}).observe(terminal, pending)
		}
		return terminal, errors.New("socket busy")
	}
	checkWorkerResult(t, f.terminal, 124, "task", "deadline passed",
		"worker", "wait", "run", "task", "-timeout", "500ms")
	task := mustTask(t, "task")
	if task.State != "active" || strings.Contains(task.Blocker, "permission") || checks != 2 {
		t.Fatalf("wait saved state %q and blocker %q after %d queries", task.State, task.Blocker, checks)
	}
	assertStoredTurn(t, running)
}

func TestWaitReportsInterruptedExtraTurnWithStoredAnswer(t *testing.T) {
	for _, mode := range []string{"continuous wait", "resume then wait"} {
		t.Run(mode, func(t *testing.T) {
			f := submittedFixture(t)
			f.terminal.inspect = sample{state: "done", seq: "11"}.observe
			mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
			deliverTurn(t, codexPayload(t, "session", "brief-turn", "original answer", "secret prompt"))
			f.terminal.inspect = sample{state: "idle", seq: "12"}.observe
			mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
			assertStoredTurn(t, finished)

			working := sample{state: "working", seq: "13"}
			interrupted := sample{state: "idle", seq: "14"}
			if mode == "resume then wait" {
				f.terminal.inspect = working.observe
				mustInvoke(t, f.terminal, "resume", "run")
				assertStoredTurn(t, running)
				f.terminal.inspect = interrupted.observe
			} else {
				checks := 0
				f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
					checks++
					if checks == 1 {
						return working.observe(terminal, pending)
					}
					return interrupted.observe(terminal, pending)
				}
			}
			checkWorkerResult(t, f.terminal, 3, "task", "without completion",
				"worker", "wait", "run", "task", "-timeout", "1s")
			assertStoredTurn(t, ended)
			if result := readResult(t); result.Text != "original answer" || result.Turn != "brief-turn" {
				t.Fatalf("stored answer = %+v", result)
			}
		})
	}
}

type sample struct {
	status, state, seq, kind string
	err                      error
}

func (s sample) observe(t transport.Terminal, _ bool) (transport.Terminal, error) {
	t.Status, t.State, t.Sequence, t.Kind = s.status, s.state, s.seq, s.kind
	if t.Status == "" {
		t.Status = "idle"
		if t.State == "working" {
			t.Status = "working"
		}
	}
	return t, s.err
}

func submittedFixture(t *testing.T) testFixture {
	t.Helper()
	f := fixture(t, 1)
	f.terminal.start = idleTestWorker
	f.terminal.inspect = sample{state: "done", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief)
	return f
}

func TestTurnCompletionAndFollowUp(t *testing.T) {
	const notStartedReason = "not_started. The brief may be in the input box. Run worker inspect and do not send it again"
	for _, tc := range []struct {
		name, state, sequence, turn, reason string
		code                                int
		followUp                            bool
	}{
		{"unchanged baseline", "done", "10", "not_started", notStartedReason, 124, false},
		{"acknowledgement", "idle", "11", "not_started", notStartedReason, 124, false},
		{"sequence regression", "done", "9", "", "sequence", 3, false},
		{"immediate done", "done", "11", "finished", "", 0, true},
		{"interrupt", "idle", "12", "ended", "without completion", 3, true},
		{"failed turn", "error", "11", "error", "turn failed", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := submittedFixture(t)
			f.terminal.inspect = sample{state: tc.state, seq: tc.sequence}.observe
			args := []string{"worker", "wait", "run", "task", "-timeout", "500ms"}
			if tc.code == 0 {
				mustInvoke(t, f.terminal, args...)
			} else {
				checkWorkerResult(t, f.terminal, tc.code, "task", tc.reason, args...)
			}
			record, err := recordedTerminal(mustTask(t, "task"))
			if err != nil || record.Turn != tc.turn {
				t.Fatalf("turn = %+v, %v", record, err)
			}
			if !tc.followUp {
				if code, _, _ := invoke(f.terminal, "worker", "report", "run", "task", "-file", f.brief); code == 0 {
					t.Fatal("report accepted a turn without an end")
				}
			}
			follow := []string{"worker", "send", "run", "task", "-brief", nextBrief(t, f.brief, 2), "-next", "2"}
			code, stdout, stderr := invoke(f.terminal, follow...)
			if (code == 0) != tc.followUp {
				t.Fatalf("follow-up = (%d, %q, %q)", code, stdout, stderr)
			}
			if tc.followUp {
				task := mustTask(t, "task")
				record, err := recordedTerminal(task)
				if err != nil || task.Attempt != 2 || record.Turn != "not_started" || record.BaselineSequence != tc.sequence ||
					record.BaselineState != tc.state {
					t.Fatalf("follow-up did not reset the attempt: %+v, %+v, %v", task, record, err)
				}
			}
		})
	}
}

func TestWaitPreservesFinishedAfterViewing(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "12"}.observe
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
	f.terminal.inspect = sample{state: "idle", seq: "13"}.observe
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief)
	record, err := recordedTerminal(mustTask(t, "task"))
	if err != nil || record.Turn != "finished" {
		t.Fatalf("viewing discarded completion: %+v, %v", record, err)
	}
}

func TestWaitOldLedger(t *testing.T) {
	for _, state := range []string{"done", "idle"} {
		t.Run(state, func(t *testing.T) {
			f := submittedFixture(t)
			if _, err := updateTask("run", "task", func(task *runs.Task) error {
				task.Terminal = json.RawMessage(`{"id":"terminal","status":"idle","dispatch":"submitted"}`)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.terminal.inspect = sample{state: state, seq: "2"}.observe
			args := []string{"worker", "wait", "run", "task"}
			if state == "done" {
				mustInvoke(t, f.terminal, args...)
			} else {
				checkWorkerResult(t, f.terminal, 3, "task", "without completion", args...)
			}
		})
	}
}

func TestResumeInterruptedDispatch(t *testing.T) {
	f := submittedFixture(t)
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.Dispatch = sending
		task.State = "uncertain"
		return storeTerminal(task, record)
	}); err != nil {
		t.Fatal(err)
	}
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	f.terminal.send = func(t transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		panic("interrupted dispatch attempted to send again")
	}
	mustInvoke(t, f.terminal, "resume", "run")
	checkWorkerResult(t, f.terminal, 3, "task", "submission is unconfirmed", "worker", "send", "run", "task", "-brief", f.brief)
	record, err := recordedTerminal(mustTask(t, "task"))
	if err != nil || record.Dispatch != "sending" || record.BaselineSequence != "10" {
		t.Fatalf("resume discarded intent: %+v, %v", record, err)
	}
}

func TestResumeRecoversUnconfirmedLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, lookupFailure string
		reserved, competing bool
	}{
		{name: "one match after timeout"},
		{name: "interrupted before recording launch", reserved: true},
		{name: "no match", lookupFailure: "no matching terminal"},
		{name: "ambiguous match", lookupFailure: "multiple matching terminals"},
		{name: "launch recorded during lookup", reserved: true, competing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, 1)
			want := transport.Terminal{
				ID: "term_recovered", Tab: "tab_recovered", Pane: "pane_recovered", Workspace: "ws_recovered",
				Name: workerName("run", "task"), Harness: "codex", Status: "starting",
			}
			if tc.reserved {
				_, err := runs.Reserve("run", runs.Reservation{
					ID: "task", Tree: f.repo, Brief: "secret prompt\n", Config: json.RawMessage(`{"harness":"codex"}`),
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
					return transport.Terminal{}, errors.New("launch timed out")
				}
				checkWorkerResult(t, f.terminal, 3, "task", "launch timed out", "worker", "start", "run", "task", "-brief", f.brief)
			}

			lookups := 0
			f.terminal.findWorker = func(name, tree, harness string) (transport.Terminal, error) {
				lookups++
				if name != want.Name || tree != f.repo || harness != want.Harness {
					t.Fatalf("unexpected lookup of %q, %q, %q", name, tree, harness)
				}
				if tc.competing {
					recorded := want
					recorded.ID = "term_already_recorded"
					if _, err := (cli{}).recordLaunch("run", "task", recorded, nil); err != nil {
						t.Fatal(err)
					}
				}
				if tc.lookupFailure != "" {
					return transport.Terminal{}, errors.New(tc.lookupFailure)
				}
				return want, nil
			}
			process := transport.ProcessIdentity{PID: 123, StartTime: "start"}
			f.terminal.process = func(string) transport.ProcessIdentity { return process }
			f.terminal.send = func(transport.Terminal, string, time.Duration) (transport.Terminal, error) {
				t.Fatal("resume submitted a brief")
				return transport.Terminal{}, nil
			}
			mustInvoke(t, f.terminal, "resume", "run")
			task := mustTask(t, "task")
			if lookups != 1 {
				t.Fatalf("resume looked up the worker %d times", lookups)
			}
			if tc.lookupFailure != "" {
				if task.State != "uncertain" || len(task.Terminal) != 0 || !strings.Contains(task.Blocker, tc.lookupFailure) {
					t.Fatalf("unrecovered task = %+v", task)
				}
				return
			}
			if tc.competing {
				want.ID = "term_already_recorded"
				process = transport.ProcessIdentity{}
			}
			record, err := recordedTerminal(task)
			if err != nil || record.Terminal != want || record.ProcessIdentity != process ||
				record.Dispatch != pending || record.Turn != notStarted || task.State != "active" {
				t.Fatalf("recovered terminal = %+v, task = %+v, error = %v", record, task, err)
			}
			f.terminal.inspect = echoTerminal
			mustInvoke(t, f.terminal, "resume", "run")
			if lookups != 1 {
				t.Fatal("resume looked up a task that already has a terminal")
			}
			if tc.name == "one match after timeout" {
				f.terminal.inspect = sample{state: "idle", seq: "1"}.observe
				f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
					return terminal, nil
				}
				mustInvoke(t, f.terminal, "worker", "send", "run", "task", "-brief", f.brief)
				sent, err := recordedTerminal(mustTask(t, "task"))
				if err != nil || sent.Dispatch != submitted {
					t.Fatalf("explicit send = %+v, %v", sent, err)
				}
			}
		})
	}
}

func TestResumeSkipsRetiredUnconfirmedLaunch(t *testing.T) {
	f := fixture(t, 1)
	f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
		return transport.Terminal{}, errors.New("launch timed out")
	}
	checkWorkerResult(t, f.terminal, 3, "task", "launch timed out", "worker", "start", "run", "task", "-brief", f.brief)
	mustInvoke(t, f.terminal, "worker", "retire", "run", "task", "-reason", "worker stopped", "-confirm-stopped")
	before := mustTask(t, "task")
	f.terminal.findWorker = func(string, string, string) (transport.Terminal, error) {
		t.Fatal("resume looked up a retired worker")
		return transport.Terminal{}, nil
	}
	mustInvoke(t, f.terminal, "resume", "run")
	if after := mustTask(t, "task"); !sameSnapshot(after, before) {
		t.Fatalf("resume changed a retired worker: %+v", after)
	}
}

func TestHelpDocumentsWorkerExitCodes(t *testing.T) {
	code, stdout, stderr := invoke(terminalAPI{}, "help")
	for _, text := range []string{"0    Command completed", "1    Command error", "3    Worker needs attention", "124  Deadline passed", "60 seconds"} {
		if code != 0 || stderr != "" || !strings.Contains(stdout, text) {
			t.Fatalf("help missing %q: (%d, %q, %q)", text, code, stdout, stderr)
		}
	}
}

func TestWaitPendingBrief(t *testing.T) {
	f := fixture(t, 1)
	f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
		return transport.Terminal{ID: "terminal", Status: "blocked", Kind: "startup/hooks"}, nil
	}
	checkWorkerResult(t, f.terminal, 3, "task", "startup/hooks", "worker", "start", "run", "task", "-brief", f.brief)
	observations := 0
	f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		if !pending {
			t.Fatal("waiting changed pending delivery")
		}
		observations++
		return sample{state: "idle", seq: "1"}.observe(terminal, pending)
	}
	checkWorkerResult(t, f.terminal, 124, "task", "brief pending", "worker", "wait", "run", "task", "-timeout", "500ms")
	record, err := recordedTerminal(mustTask(t, "task"))
	if err != nil || record.Dispatch != "pending" || record.Turn != "not_started" || observations != 2 {
		t.Fatalf("wait touched the pending brief: %+v, %v, %d observations", record, err, observations)
	}
}

func TestWaitRechecksAfterQueryCrossesDeadline(t *testing.T) {
	f := submittedFixture(t)
	clock := &fakeClock{time: time.Unix(1, 0)}
	clock.install(&f.terminal)
	checks := 0
	f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		checks++
		if checks == 1 {
			clock.time = clock.time.Add(2 * time.Second)
			return sample{state: "working", seq: "11"}.observe(terminal, pending)
		}
		return sample{state: "done", seq: "12"}.observe(terminal, pending)
	}
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task", "-timeout", "1s")
	if checks != 2 || !clock.time.Equal(time.Unix(3, 0)) {
		t.Fatalf("wait checked %d times and finished at %v", checks, clock.time)
	}
}

func TestDispatchUsesSavedReceiptOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		observation  sample
	}{
		{"blocked", "permission", sample{status: "blocked", state: "working", seq: "11", kind: "permission"}},
		{"exited", "terminal exited", sample{status: "exited"}},
		{"turn error", "turn failed", sample{state: "error", seq: "11"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, 1)
			f.terminal.start = idleTestWorker
			f.terminal.inspect = sample{state: "done", seq: "10"}.observe
			f.terminal.send = func(ready transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				parallel := f.terminal
				parallel.inspect = tc.observation.observe
				mustInvoke(t, parallel, "resume", "run")
				return ready, nil
			}
			checkWorkerResult(t, f.terminal, 3, "task", tc.reason, "worker", "start", "run", "task", "-brief", f.brief)
		})
	}
}

func TestWaitReloadsChangedObservation(t *testing.T) {
	f := submittedFixture(t)
	clock := &fakeClock{time: time.Unix(1, 0)}
	begin := clock.time
	clock.install(&f.terminal)
	parallel := f.terminal
	parallel.inspect = sample{state: "working", seq: "11"}.observe
	var checks []time.Duration
	f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		checks = append(checks, clock.time.Sub(begin))
		if len(checks) == 1 {
			mustInvoke(t, parallel, "resume", "run")
		}
		if clock.time.Before(begin.Add(1500 * time.Millisecond)) {
			return sample{state: "working", seq: "11"}.observe(terminal, pending)
		}
		return sample{state: "done", seq: "12"}.observe(terminal, pending)
	}
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task", "-timeout", "1500ms")
	if !slices.Equal(checks, []time.Duration{0, time.Second, 1500 * time.Millisecond}) {
		t.Fatalf("observations at %v", checks)
	}
}

func TestWaitRejectsNewAttempt(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
	parallel := f.terminal
	f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		mustInvoke(t, parallel, "worker", "send", "run", "task", "-brief", nextBrief(t, f.brief, 2), "-next", "2")
		return sample{state: "done", seq: "11"}.observe(terminal, pending)
	}
	code, _, stderr := invoke(f.terminal, "worker", "wait", "run", "task", "-timeout", "1s")
	if code != 1 || !strings.Contains(stderr, "attempt changed") {
		t.Fatalf("wait = (%d, %q)", code, stderr)
	}
	task := mustTask(t, "task")
	record, err := recordedTerminal(task)
	if err != nil || task.Attempt != 2 || record.Turn != notStarted {
		t.Fatalf("new attempt changed by wait: %+v, %+v (%v)", task, record, err)
	}
}

func TestDispatchReloadsChangedObservation(t *testing.T) {
	for _, parallelSend := range []bool{false, true} {
		name := "resume"
		if parallelSend {
			name = "send"
		}
		t.Run(name, func(t *testing.T) {
			f := fixture(t, 1)
			f.terminal.start = idleTestWorker
			sends := 0
			f.terminal.send = func(ready transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				sends++
				return ready, nil
			}
			parallel := f.terminal
			parallel.inspect = sample{state: "idle", seq: "2"}.observe
			checks := 0
			f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
				checks++
				if checks == 1 {
					if parallelSend {
						mustInvoke(t, parallel, "worker", "send", "run", "task", "-brief", f.brief)
					} else {
						mustInvoke(t, parallel, "resume", "run")
					}
				}
				return sample{state: "idle", seq: "2"}.observe(terminal, pending)
			}
			code, _, stderr := invoke(f.terminal, "worker", "start", "run", "task", "-brief", f.brief)
			if (!parallelSend && code != 0) || (parallelSend && code != 1) || sends != 1 {
				t.Fatalf("start = (%d, %q), sends = %d", code, stderr, sends)
			}
		})
	}
}

func TestDispatchToleratesQueryFailures(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		err                    error
		failures, checks, code int
	}{
		{"two transient failures", errors.New("socket busy"), 2, 3, 0},
		{"three consecutive failures", errors.New("socket busy"), 3, 3, 3},
		{"lost identity", transport.ErrIdentity, 1, 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, 1)
			clock := &fakeClock{time: time.Unix(1, 0)}
			clock.install(&f.terminal)
			f.terminal.start = idleTestWorker
			checks, sends := 0, 0
			f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
				checks++
				if checks <= tc.failures {
					return terminal, tc.err
				}
				return sample{state: "idle", seq: "1"}.observe(terminal, pending)
			}
			f.terminal.send = func(ready transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				sends++
				return ready, nil
			}
			args := []string{"worker", "start", "run", "task", "-brief", f.brief}
			wantSends := 0
			if tc.code == 0 {
				mustInvoke(t, f.terminal, args...)
				wantSends = 1
			} else {
				checkWorkerResult(t, f.terminal, tc.code, "task", tc.err.Error(), args...)
			}
			if checks != tc.checks || sends != wantSends {
				t.Fatalf("checks = %d, sends = %d", checks, sends)
			}
		})
	}
}

// nextBrief writes a new instruction, because a follow-up must not repeat a brief.
func nextBrief(t *testing.T, brief string, attempt int) string {
	t.Helper()
	path := brief + "-" + strconv.Itoa(attempt)
	if err := os.WriteFile(path, []byte("instruction "+strconv.Itoa(attempt)), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
