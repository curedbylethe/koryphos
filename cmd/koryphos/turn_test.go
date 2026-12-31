package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

func codexPayload(t *testing.T, session, turn, text string, input ...string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"type": "agent-turn-complete", "thread-id": session, "turn-id": turn,
		"cwd": "/fake", "last-assistant-message": text, "input-messages": input, "session_id": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(payload)
}

func deliverTurn(t *testing.T, payload string) {
	t.Helper()
	if code, out, err := invoke(terminalAPI{}, "turn", os.Getenv("XDG_STATE_HOME"), "run", "task", payload); code != 0 || out != "" || err != "" {
		t.Fatalf("receiver = (%d, %q, %q)", code, out, err)
	}
}

func readResult(t *testing.T, flags ...string) workerResponse {
	t.Helper()
	code, out, stderr := invoke(terminalAPI{}, append([]string{"worker", "result", "run", "task"}, flags...)...)
	var result workerResponse
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &result) != nil {
		t.Fatalf("result = (%d, %q, %q)", code, out, stderr)
	}
	return result
}

// Enter the production CLI in a child so argv and stdin cross a process boundary.
func TestTurnProcess(t *testing.T) {
	for i, arg := range os.Args {
		if arg == "--" && os.Getenv("KORYPHOS_TEST_TURN_PROCESS") == "1" {
			os.Args = append(os.Args[:1], os.Args[i+1:]...)
			main()
		}
	}
}

func turnProcess(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, append([]string{"-test.run=^TestTurnProcess$", "--"}, args...)...)
	// Keep race checks active and remove the race runtime's exit-only sleep.
	cmd.Env = append(os.Environ(), "KORYPHOS_TEST_TURN_PROCESS=1",
		"GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	return cmd
}

func TestTurnCodexCompleteResponse(t *testing.T) {
	submittedFixture(t)
	text := strings.Repeat("quotes \"' and \\ and فارسی 🙂\n", 5000)
	cmd := turnProcess(t, "turn", os.Getenv("XDG_STATE_HOME"), "run", "task", codexPayload(t, "session", "one", text, "secret prompt", "private input"))
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("receiver = %q, %v", out, err)
	}
	result := readResult(t)
	if result.Run != "run" || result.Task != "task" || result.Attempt != 1 || result.Session != "" ||
		result.Turn != "one" || result.ReceivedAt.IsZero() || result.Text != text {
		t.Fatal("result metadata or full text differs")
	}
	entry := mustTask(t, "task").Attempts[1].Response
	file, err := os.Stat(entry.File)
	dir, _ := runs.Dir("run")
	if err != nil || file.Mode().Perm() != 0600 || filepath.Dir(entry.File) != dir || entry.Bytes != len(text) {
		t.Fatalf("response file = %+v, %v", file, err)
	}
	deliverTurn(t, codexPayload(t, "session", "two", "another response"))
	if result := readResult(t); result.Turn != "two" || result.Text != "another response" {
		t.Fatalf("latest result = %+v", result)
	}
	deliverTurn(t, codexPayload(t, "session", "three", ""))
	if result := readResult(t); result.Turn != "three" || result.Text != "" {
		t.Fatalf("empty result = %+v", result)
	}
}

func TestTurnClaudeStop(t *testing.T) {
	submittedFixture(t)
	cmd := turnProcess(t, "turn", os.Getenv("XDG_STATE_HOME"), "run", "task")
	cmd.Stdin = strings.NewReader(`{"hook_event_name":"Stop","session_id":"claude-session","cwd":"/fake","last_assistant_message":"hello\nworld","input-messages":42}`)
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("receiver = %q, %v", out, err)
	}
	if result := readResult(t); result.Session != "" || result.Turn != "" || result.Text != "hello\nworld" {
		t.Fatalf("Claude result = %+v", result)
	}
	deliver := turnProcess(t, "turn", os.Getenv("XDG_STATE_HOME"), "run", "task")
	deliver.Stdin = strings.NewReader(`{"hook_event_name":"Stop","session_id":"claude-session","prompt_id":"prompt","last_assistant_message":"next"}`)
	if out, err := deliver.CombinedOutput(); err != nil || len(out) != 0 || readResult(t).Turn != "prompt" {
		t.Fatalf("Claude prompt receiver = %q, %v", out, err)
	}
}

func TestTurnAttemptAttribution(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "12"}.observe
	task := mustTask(t, "task")
	task, err := (cli{terminal: f.terminal}).followUp("run", task, 2, "second brief", "")
	if err != nil {
		t.Fatal(err)
	}
	deliverTurn(t, codexPayload(t, "session", "late", "first response", "secret prompt"))
	assertMissingResult(t, "attempt 2")
	if result := readResult(t, "-attempt", "1"); result.Turn != "late" {
		t.Fatalf("late result = %+v", result)
	}
	if _, err := (cli{terminal: f.terminal}).dispatch("run", task, "second brief"); err != nil {
		t.Fatal(err)
	}
	deliverTurn(t, codexPayload(t, "session", "old", "old response", "  secret prompt \n"))
	assertMissingResult(t, "attempt 2")
	if result := readResult(t, "-attempt", "1"); result.Turn != "old" {
		t.Fatalf("old result = %+v", result)
	}
	deliverTurn(t, codexPayload(t, "session", "new", "new response", "secret prompt", " second brief "))
	if result := readResult(t); result.Attempt != 2 || result.Turn != "new" {
		t.Fatalf("latest matching attempt = %+v", result)
	}
}

func TestTurnReceiptDuringSubmission(t *testing.T) {
	f := fixture(t, 1)
	f.terminal.start = idleTestWorker
	f.terminal.inspect = sample{state: "idle", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		deliverTurn(t, codexPayload(t, "session", "one", "fast response", "secret prompt"))
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief)
	record, err := recordedTerminal(mustTask(t, "task"))
	if err != nil || record.Dispatch != submitted || record.Turn != finished {
		t.Fatalf("submission lost its completion: %+v, %v", record, err)
	}
}

func TestTurnRejectedPayloads(t *testing.T) {
	submittedFixture(t)
	payload := codexPayload(t, "session", "first", "kept", "secret prompt")
	deliverTurn(t, payload)
	for _, test := range []struct {
		name, run, task, input, diagnostic string
	}{
		{"foreign session", "run", "task", codexPayload(t, "foreign", "other", "discarded", "secret prompt"), "different session"},
		{"unknown run", "missing", "task", payload, "missing"},
		{"unknown task", "run", "missing", payload, "unknown task"},
		{"malformed JSON", "run", "task", "{", "decode completion payload"},
		{"other Codex event", "run", "task", `{"type":"other","input-messages":42}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			code, stdout, stderr := invoke(terminalAPI{}, "turn", os.Getenv("XDG_STATE_HOME"), test.run, test.task, test.input)
			if code != 0 || stdout != "" || (test.diagnostic == "" && stderr != "") ||
				(test.diagnostic != "" && (!strings.Contains(stderr, test.diagnostic) || strings.Count(stderr, "\n") != 1)) {
				t.Fatalf("receiver = (%d, %q, %q)", code, stdout, stderr)
			}
			if result := readResult(t); result.Turn != "first" || result.Text != "kept" {
				t.Fatalf("rejected payload changed result: %+v", result)
			}
		})
	}
	var stdout, stderr bytes.Buffer
	input := strings.NewReader(`{"hook_event_name":"PreToolUse","session_id":1}`)
	if code := executeWithInput([]string{"turn", os.Getenv("XDG_STATE_HOME"), "unknown", "task"}, input, &stdout, &stderr, terminalAPI{}); code != 0 ||
		stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("other Claude event = (%d, %q, %q)", code, &stdout, &stderr)
	}
}

func TestTurnParallelReceivers(t *testing.T) {
	submittedFixture(t)
	const count = 8
	type child struct {
		cmd *exec.Cmd
		out bytes.Buffer
	}
	children := make([]child, count)
	for i := range children {
		child := &children[i]
		n := strconv.Itoa(i)
		child.cmd = turnProcess(t, "turn", os.Getenv("XDG_STATE_HOME"), "run", "task", codexPayload(t, "same-session", n, "response "+n, "secret prompt"))
		child.cmd.Stdout, child.cmd.Stderr = &child.out, &child.out
		if err := child.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = child.cmd.Process.Kill() })
	}
	for i := range children {
		child := &children[i]
		if err := child.cmd.Wait(); err != nil || child.out.Len() != 0 {
			t.Fatalf("receiver %d = %q, %v", i, &child.out, err)
		}
	}
	result := readResult(t)
	if result.Text != "response "+result.Turn {
		t.Fatalf("result = %+v", result)
	}
	dir, _ := runs.Dir("run")
	files, err := filepath.Glob(filepath.Join(dir, "*.response"))
	if err != nil || len(files) != count {
		t.Fatalf("response files = %v, %v", files, err)
	}
}

func assertMissingResult(t *testing.T, detail string) {
	t.Helper()
	var terminal terminalAPI
	(&fakeClock{}).install(&terminal)
	code, stdout, stderr := invoke(terminal, "worker", "result", "run", "task")
	if code != 1 || stdout != "" || !strings.Contains(stderr, "no stored response") ||
		!strings.Contains(stderr, "worker inspect shows only the screen") || !strings.Contains(stderr, detail) {
		t.Fatalf("missing result = (%d, %q, %q)", code, stdout, stderr)
	}
}

func TestTurnReceiptAndStoredReport(t *testing.T) {
	for _, status := range []string{"idle", "closed", "exited"} {
		t.Run(status, func(t *testing.T) {
			f := submittedFixture(t)
			deliverTurn(t, codexPayload(t, "session", "one", "full response\n", "secret prompt"))
			f.terminal.inspect = sample{state: "working", seq: "12"}.observe
			code, _, stderr := invoke(f.terminal, "worker", "report", "run", "task")
			if code != 1 || !strings.Contains(stderr, "turn is running") {
				t.Fatalf("running report = %d, %q", code, stderr)
			}
			switch status {
			case "idle":
				f.terminal.inspect = sample{state: "idle", seq: "13"}.observe
				mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
			case "closed":
				f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
					return terminal, transport.ErrTerminalMissing
				}
			case "exited":
				f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
					terminal.Status = "exited"
					return terminal, nil
				}
			}
			if result := readResult(t); result.Text != "full response\n" {
				t.Fatalf("result = %+v", result)
			}
			mustInvoke(t, f.terminal, "worker", "report", "run", "task")
			task := mustTask(t, "task")
			record, err := recordedTerminal(task)
			if err != nil || task.Report != "full response\n" || task.State != "reported" || record.Turn != finished {
				t.Fatalf("report = %+v, %+v, %v", task, record, err)
			}
		})
	}
}

func TestTurnMissingResponse(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "12"}.observe
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
	assertMissingResult(t, "attempt 1")
	code, _, stderr := invoke(f.terminal, "worker", "report", "run", "task")
	if code != 1 || !strings.Contains(stderr, "no stored response") {
		t.Fatalf("report = %d, %q", code, stderr)
	}
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.Harness = "opencode"
		return storeTerminal(task, record)
	}); err != nil {
		t.Fatal(err)
	}
	assertMissingResult(t, "OpenCode has no completion interface")
}

func TestTurnLaunchStateHome(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	for _, harness := range []string{"codex", "claude", "opencode"} {
		t.Run(harness, func(t *testing.T) {
			f := fixture(t, 1)
			bin := filepath.Join(t.TempDir(), "bin=v2")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			script := "#!/bin/sh\nprintf '%s\\n' \"$XDG_STATE_HOME\"\n"
			if err := os.WriteFile(filepath.Join(bin, harness), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			runID := "run-" + harness
			mustInvoke(t, f.terminal, "run", "create", runID)
			f.terminal.start = func(_, _, _, _, _ string, argv []string) (transport.Terminal, error) {
				if argv[0] != filepath.Join(bin, harness) {
					t.Fatalf("%s argv = %q", harness, argv)
				}
				if harness == "opencode" {
					if len(argv) != 2 {
						t.Fatalf("OpenCode argv = %q", argv)
					}
				} else if !strings.Contains(strings.Join(argv[1:], " "), os.Getenv("XDG_STATE_HOME")) {
					t.Fatalf("%s receiver argv = %q", harness, argv)
				}
				cmd := exec.Command(argv[0], argv[1:]...)
				cmd.Env = append(os.Environ(), "XDG_STATE_HOME=/fake/cmux-state")
				if out, err := cmd.CombinedOutput(); err != nil || string(out) != "/fake/cmux-state\n" {
					t.Fatalf("%s launch = %q, %v", harness, out, err)
				}
				return transport.Terminal{ID: "terminal", Status: "blocked"}, nil
			}
			args := []string{"worker", "start", runID, "task", "-brief", f.brief, "-harness", harness}
			dry := f.terminal
			dry.start = func(_, _, _, _, _ string, _ []string) (transport.Terminal, error) {
				return transport.Terminal{}, errors.New("dry run launched")
			}
			if code, out, stderr := invoke(dry, append(args, "-dry-run")...); code != 0 || stderr != "" ||
				strings.Contains(out, "XDG_STATE_HOME") || strings.Contains(out, "notify") || strings.Contains(out, "Stop") {
				t.Fatalf("dry run = (%d, %q, %q)", code, out, stderr)
			}
			if code, _, stderr := invoke(f.terminal, args...); code != attentionExit || !strings.Contains(stderr, "dialog") {
				t.Fatalf("fake launch = %d, %q", code, stderr)
			}
		})
	}
}

func TestStoredTurnObservations(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.read = func(transport.Terminal) (string, error) { return "", nil }
	f.terminal.inspect = sample{state: "working", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "inspect", "run", "task")
	deliverTurn(t, codexPayload(t, "session", "one", "response", "secret prompt"))
	assertStoredTurn(t, finished)

	for _, test := range []struct {
		observation sample
		want        string
	}{
		{sample{state: "idle", seq: "10"}, finished},
		{sample{state: "idle", seq: "20"}, finished},
		{sample{state: "working", seq: "21"}, running},
		{sample{state: "idle", seq: "22"}, ended},
		{sample{status: "blocked", state: "blocked", seq: "23"}, running},
		{sample{state: "error", seq: "24"}, turnError},
	} {
		f.terminal.inspect = test.observation.observe
		mustInvoke(t, f.terminal, "worker", "inspect", "run", "task")
		assertStoredTurn(t, test.want)
	}
}

func assertStoredTurn(t *testing.T, want string) {
	t.Helper()
	task := mustTask(t, "task")
	record, err := recordedTerminal(task)
	if err != nil || record.Turn != want {
		t.Fatalf("stored turn = %q, want %q (%v), blocker = %q", record.Turn, want, err, task.Blocker)
	}
}

func TestReportAfterStoredTurnCloses(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.read = func(transport.Terminal) (string, error) { return "", nil }
	f.terminal.inspect = sample{state: "working", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "inspect", "run", "task")
	deliverTurn(t, codexPayload(t, "session", "one", "response", "secret prompt"))
	f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
		return terminal, transport.ErrTerminalMissing
	}
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	if task := mustTask(t, "task"); task.State != "reported" || task.Report != "response" {
		t.Fatalf("report = %+v", task)
	}
}

func TestWaitReloadsStoredTurn(t *testing.T) {
	f := submittedFixture(t)
	checks := 0
	f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		checks++
		// Publish after wait reads the snapshot, before it records the idle observation.
		if checks == 1 {
			deliverTurn(t, codexPayload(t, "session", "one", "response", "secret prompt"))
		}
		return sample{state: "idle", seq: "13"}.observe(terminal, pending)
	}
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
	if task := mustTask(t, "task"); checks != 2 || task.Blocker != "" {
		t.Fatalf("wait inspected %d times, blocker = %q", checks, task.Blocker)
	}
	assertStoredTurn(t, finished)
}

func TestCodexTitleSession(t *testing.T) {
	for _, order := range []string{"title before worker", "title after worker"} {
		t.Run(order, func(t *testing.T) {
			submittedFixture(t)
			title := codexPayload(t, "title-session", "title", `{"title":"Test task"}`, "Generate a concise, single-line task title")
			worker := codexPayload(t, "worker-session", "one", "first response", "  secret prompt\n")
			if order == "title before worker" {
				deliverTurn(t, title)
				assertMissingResult(t, "attempt 1")
			}
			deliverTurn(t, worker)
			if order == "title after worker" {
				deliverTurn(t, title)
			}
			if got := readResult(t); got.Session != "" || got.Text != "first response" {
				t.Fatalf("worker result = %+v", got)
			}
			deliverTurn(t, codexPayload(t, "worker-session", "manual", "manual response", "user-typed message"))
			if got := readResult(t); got.Turn != "manual" {
				t.Fatalf("manual result = %+v", got)
			}
		})
	}
}

func TestFollowUpRejectsRepeatedBrief(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "12"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	before := mustTask(t, "task")
	if code, _, stderr := invoke(f.terminal, "worker", "send", "run", "task", "-brief", f.brief, "-next", "2"); code != 1 || !strings.Contains(stderr, "identical to the brief of attempt 1") {
		t.Fatalf("repeated brief = (%d, %q)", code, stderr)
	}
	if after := mustTask(t, "task"); after.Attempt != 1 || !sameSnapshot(after, before) {
		t.Fatalf("refused follow-up changed the task: %+v", after)
	}
	next := []string{"worker", "send", "run", "task", "-brief", nextBrief(t, f.brief, 2), "-next", "2"}
	if err := os.Rename(before.Brief, before.Brief+".lost"); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := invoke(f.terminal, next...); code != 1 || !strings.Contains(stderr, "cannot rule out a repeated brief") || mustTask(t, "task").Attempt != 1 {
		t.Fatalf("follow-up without the earlier brief = (%d, %q)", code, stderr)
	}
	if err := os.Rename(before.Brief+".lost", before.Brief); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, next...)

	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		task.Attempts = nil // The ledger of an older version.
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.terminal.inspect = sample{state: "done", seq: "14"}.observe
	mustInvoke(t, f.terminal, "worker", "send", "run", "task", "-brief", nextBrief(t, f.brief, 3), "-next", "3")
}

func TestWaitForStoredResponse(t *testing.T) {
	for _, test := range []struct {
		action, harness string
		delay           time.Duration
	}{
		{"result", "codex", 1600 * time.Millisecond},
		{"report", "codex", 1600 * time.Millisecond},
		{"result", "claude", 5 * time.Second},
		{"report", "claude", 5 * time.Second},
		{"result", "codex", 0},
		{"report", "codex", 0},
	} {
		t.Run(fmt.Sprintf("%s/%s/%v", test.action, test.harness, test.delay), func(t *testing.T) {
			f := submittedFixture(t)
			if _, err := updateTask("run", "task", func(task *runs.Task) error {
				record, err := recordedTerminal(task)
				if err != nil {
					return err
				}
				record.Harness = test.harness
				return storeTerminal(task, record)
			}); err != nil {
				t.Fatal(err)
			}
			f.terminal.inspect = sample{state: "done", seq: "12"}.observe
			if test.action == "result" {
				mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
			}
			clock := &fakeClock{}
			clock.install(&f.terminal)
			start := clock.time
			didDeliver := false
			f.terminal.sleep = func(d time.Duration) {
				clock.time = clock.time.Add(d)
				if test.delay == 0 || didDeliver || clock.time.Sub(start) < test.delay {
					return
				}
				didDeliver = true
				if test.harness == "codex" {
					deliverTurn(t, codexPayload(t, "session", "one", "late response", "secret prompt"))
					return
				}
				var stdout, stderr bytes.Buffer
				input := strings.NewReader(`{"hook_event_name":"Stop","session_id":"session","last_assistant_message":"late response"}`)
				if code := executeWithInput([]string{"turn", os.Getenv("XDG_STATE_HOME"), "run", "task"}, input, &stdout, &stderr, f.terminal); code != 0 || stdout.Len() != 0 || stderr.Len() != 0 {
					t.Fatalf("Claude receiver = (%d, %q, %q)", code, &stdout, &stderr)
				}
			}
			code, out, stderr := invoke(f.terminal, "worker", test.action, "run", "task")
			elapsed := clock.time.Sub(start)
			if test.delay == 0 {
				if code != 1 || !strings.Contains(stderr, "no stored response") || elapsed != 5*time.Second {
					t.Fatalf("timeout after %v = (%d, %q, %q)", elapsed, code, out, stderr)
				}
			} else if code != 0 || !strings.Contains(out, "late response") || elapsed < test.delay || elapsed > 5*time.Second {
				t.Fatalf("response after %v = (%d, %q, %q)", elapsed, code, out, stderr)
			}
		})
	}
}

func TestReportReloadsStoredTurn(t *testing.T) {
	f := submittedFixture(t)
	delivered := false
	f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
		if !delivered {
			delivered = true
			deliverTurn(t, codexPayload(t, "session", "one", "late response", "secret prompt"))
		}
		return terminal, transport.ErrTerminalMissing
	}
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	if got := mustTask(t, "task").Report; got != "late response" {
		t.Fatalf("report = %q", got)
	}
}

func TestReportRejectsExplicitEmptyFile(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "idle", seq: "13"}.observe
	deliverTurn(t, codexPayload(t, "session", "one", "response", "secret prompt"))
	code, _, stderr := invoke(f.terminal, "worker", "report", "run", "task", "-file", "")
	if code != 1 || !strings.Contains(stderr, "-file is required") {
		t.Fatalf("report with an empty filename = %d, %q", code, stderr)
	}
	if task := mustTask(t, "task"); task.State == "reported" || task.Report != "" {
		t.Fatalf("invalid filename recorded a report: %+v", task)
	}
}

func TestTurnReceiverUsesExplicitStateHome(t *testing.T) {
	submittedFixture(t)
	cmd := turnProcess(t, "turn", os.Getenv("XDG_STATE_HOME"), "run", "task",
		codexPayload(t, "session", "one", "response", "secret prompt"))
	cmd.Env = append(cmd.Env, "XDG_STATE_HOME="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("receiver = %q, %v", out, err)
	}
	if got := readResult(t); got.Text != "response" {
		t.Fatalf("result = %+v", got)
	}
}

func TestTurnKeepsRetiredWorker(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "12"}.observe
	mustInvoke(t, f.terminal, "worker", "retire", "run", "task", "-reason", "replaced")
	before := mustTask(t, "task")
	payload := codexPayload(t, "session", "late", "late response", "secret prompt")
	code, _, stderr := invoke(terminalAPI{}, "turn", os.Getenv("XDG_STATE_HOME"), "run", "task", payload)
	if after := mustTask(t, "task"); code != 0 || !strings.Contains(stderr, "is retired") || !reflect.DeepEqual(after, before) {
		t.Fatalf("late response changed a retired worker: (%d, %q), %+v", code, stderr, after)
	}
}

func TestResumeKeepsAnswerToInterruptedDispatch(t *testing.T) {
	for _, state := range []string{"done", "idle"} {
		t.Run(state, func(t *testing.T) {
			f := submittedFixture(t)
			setDispatch(t, sending)
			f.terminal.send = func(transport.Terminal, string, time.Duration) (transport.Terminal, error) {
				panic("answered brief was sent again")
			}
			deliverTurn(t, codexPayload(t, "session", "one", "response", "secret prompt"))
			f.terminal.inspect = sample{state: state, seq: "12"}.observe
			mustInvoke(t, f.terminal, "resume", "run")
			assertStoredTurn(t, finished)
			if code, _, _ := invoke(f.terminal, "worker", "send", "run", "task", "-brief", f.brief); code == 0 {
				t.Fatal("answered brief was accepted again")
			}
			f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
				return terminal, transport.ErrTerminalMissing
			}
			mustInvoke(t, f.terminal, "worker", "report", "run", "task")
			if task := mustTask(t, "task"); task.State != "reported" || task.Report != "response" {
				t.Fatalf("report = %+v", task)
			}
		})
	}
}

func TestLateAnswerAfterRecordedExit(t *testing.T) {
	f := submittedFixture(t)
	setDispatch(t, sending)
	f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
		terminal.Status = "exited"
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "resume", "run")
	deliverTurn(t, codexPayload(t, "session", "late", "late response", "secret prompt"))
	mustInvoke(t, f.terminal, "resume", "run")
	if task := mustTask(t, "task"); task.State != "failed" || !strings.Contains(task.Blocker, "after the turn finished") {
		t.Fatalf("exit after an answer = %+v", task)
	}
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
}

func TestAnswerAndResumeDuringSubmission(t *testing.T) {
	f := fixture(t, 1)
	f.terminal.start = idleTestWorker
	f.terminal.inspect = sample{state: "idle", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		deliverTurn(t, codexPayload(t, "session", "one", "fast response", "secret prompt"))
		resumed := f.terminal
		resumed.inspect = sample{state: "done", seq: "12"}.observe
		mustInvoke(t, resumed, "resume", "run")
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief)
	record, err := recordedTerminal(mustTask(t, "task"))
	if task := mustTask(t, "task"); err != nil || task.State != "active" || record.Turn != finished || record.Sequence != "12" {
		t.Fatalf("submission = %+v, %+v, %v", task, record, err)
	}
}

func TestLateAnswerAfterConfirmedExit(t *testing.T) {
	for dispatch, stored := range map[string]bool{submitted: true, pending: false} {
		t.Run(dispatch, func(t *testing.T) {
			f := submittedFixture(t)
			setDispatch(t, dispatch)
			f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
				terminal.Status = "exited"
				return terminal, nil
			}
			mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-confirm-stopped")
			before := mustTask(t, "task")
			code, _, _ := invoke(terminalAPI{}, "turn", os.Getenv("XDG_STATE_HOME"), "run", "task", codexPayload(t, "session", "late", "late response", "secret prompt"))
			if stored && code != 0 {
				t.Fatalf("late answer refused with exit %d", code)
			}
			after := mustTask(t, "task")
			if after.State != "reported" || after.Report != before.Report {
				t.Fatalf("late answer changed the report: %+v", after)
			}
			if got := after.Attempts[1].Response != nil; got != stored {
				t.Fatalf("answer stored = %t, want %t", got, stored)
			}
		})
	}
}

func setDispatch(t *testing.T, dispatch string) {
	t.Helper()
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.Dispatch, record.Turn = dispatch, notStarted
		if dispatch == sending {
			task.State = "uncertain"
		}
		return storeTerminal(task, record)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMatchCodexBriefs(t *testing.T) {
	for _, test := range []struct {
		name    string
		briefs  []string // an empty brief stands for a lost file
		input   []string
		want    int
		wantErr bool
	}{
		{"complete history", []string{"A", "B"}, []string{"A", "typed", " B "}, 2, false},
		{"late answer", []string{"A", "B"}, []string{"A"}, 1, false},
		{"compacted history", []string{"A", "B", "C"}, []string{"summary", "C"}, 3, false},
		{"late answer in a compacted history", []string{"A", "B", "C"}, []string{"summary", "B"}, 2, false},
		{"lost older brief", []string{"", "B"}, []string{"A", "B"}, 2, false},
		{"lost current brief", []string{"A", ""}, []string{"A", "B"}, 0, true},
		{"other session", []string{"A"}, []string{"make a title for A"}, 0, false},
		{"no input", []string{"A"}, nil, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			task := &runs.Task{Attempt: len(test.briefs)}
			for i, brief := range test.briefs {
				path := filepath.Join(dir, strconv.Itoa(i))
				if brief != "" {
					if err := os.WriteFile(path, []byte(brief+"\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				task.SaveAttempt(i+1, runs.AttemptRecord{Brief: path})
				task.Brief = path
			}
			got, err := matchCodexBriefs(task, task.Attempt, test.input)
			if got != test.want || (err != nil) != test.wantErr {
				t.Fatalf("attempt = %d, %v; want %d, error %t", got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestTurnResumeRejectsForeignSession(t *testing.T) {
	f := sessionFixture(t, "read-only")
	mustInvoke(t, f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task")
	args := []string{os.Getenv("XDG_STATE_HOME"), "run", "new"}
	err := receiveTurn(append(slices.Clone(args), codexPayload(t, "foreign-private-id", "second", "old output", "new follow-up instruction")), strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "different session") || strings.Contains(err.Error(), "foreign-private-id") ||
		mustTask(t, "new").Attempts[1].Response != nil {
		t.Fatalf("foreign session receipt = %v", err)
	}
	err = receiveTurn(append(args, codexPayload(t, privateSession, "second", "new output", "new follow-up instruction")), strings.NewReader(""))
	if err != nil || mustTask(t, "new").Attempts[1].Response == nil {
		t.Fatalf("matching resumed receipt = %v", err)
	}
}

func TestTurnReviewIsolationAcrossObjectiveFamily(t *testing.T) {
	f := sessionFixture(t, "read-only")
	mustInvoke(t, f.terminal, "run", "create", "linked")
	const descendantID = "private-descendant-native-id"
	// Link through both replacement and session ancestry across runs. Keep
	// distinct objective names and change settings so neither is a shortcut.
	if _, err := runs.Update("linked", func(run *runs.Run) error {
		run.Tasks["replacement"] = &runs.Task{ID: "replacement", State: "reported",
			Objective: "linked/replacement", Replaces: "run/task", Config: json.RawMessage(`{"harness":"claude","sandbox":"default","native_profile":"different"}`)}
		run.Tasks["descendant"] = &runs.Task{ID: "descendant", State: "retired",
			Objective: "linked/descendant", Session: &runs.SessionAffinity{Predecessor: "linked/replacement"},
			Attempts: map[int]runs.AttemptRecord{1: {PriorTurns: []runs.ResponseTurn{{Session: descendantID, Turn: "old"}}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := invoke(f.terminal, "worker", "start", "run", "reviewer", "-brief", f.brief,
		"-sandbox", "read-only", "-reviews", "task", "-resume-from", "task", "-fallback-fresh"); code == 0 ||
		!strings.Contains(stderr, "review_isolation") {
		t.Fatalf("review resume = %d, %q", code, stderr)
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "reviewer", "-brief", f.brief, "-sandbox", "read-only", "-reviews", "task")
	stateHome := os.Getenv("XDG_STATE_HOME")
	for _, id := range []string{privateSession, descendantID} {
		cmd := turnProcess(t, "turn", stateHome, "run", "reviewer",
			codexPayload(t, id, "review", "foreign answer", "new follow-up instruction"))
		cmd.Env = append(cmd.Env, "XDG_STATE_HOME="+t.TempDir())
		output, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(output), "review_isolation") || strings.Contains(string(output), id) {
			t.Fatalf("review family receipt = %q, %v", output, err)
		}
	}
	err := receiveTurn([]string{stateHome, "run", "reviewer",
		codexPayload(t, "independent-review-id", "review", "independent answer", "new follow-up instruction")}, strings.NewReader(""))
	if err != nil || mustTask(t, "reviewer").Attempts[1].Response == nil {
		t.Fatalf("independent receipt = %v", err)
	}
}

func TestTurnReviewIsolationWithDelayedAndConcurrentReceipts(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		name := "review first"
		if concurrent {
			name = "concurrent"
		}
		t.Run(name, func(t *testing.T) {
			f := sessionFixture(t, "read-only")
			mustInvoke(t, f.terminal, "run", "create", "linked")
			mustInvoke(t, f.terminal, "worker", "start", "linked", "implementation", "-brief", f.brief,
				"-sandbox", "read-only", "-replaces", "run/task")
			mustInvoke(t, f.terminal, "worker", "start", "run", "reviewer", "-brief", f.brief,
				"-sandbox", "read-only", "-reviews", "task")
			stateHome := os.Getenv("XDG_STATE_HOME")
			payload := codexPayload(t, "shared-receipt-session", "first", "completed", "new follow-up instruction")
			review := []string{stateHome, "run", "reviewer", payload}
			implementation := []string{stateHome, "linked", "implementation", payload}
			var accepted, rejected error
			if concurrent {
				start := make(chan struct{})
				results := make(chan error, 2)
				for _, args := range [][]string{review, implementation} {
					go func() {
						<-start
						results <- receiveTurn(args, strings.NewReader(""))
					}()
				}
				close(start)
				accepted, rejected = <-results, <-results
				if rejected == nil {
					accepted, rejected = rejected, accepted
				}
			} else {
				accepted = receiveTurn(review, strings.NewReader(""))
				rejected = receiveTurn(implementation, strings.NewReader(""))
			}
			impl, err := loadTask("linked", "implementation")
			if err != nil {
				t.Fatal(err)
			}
			reviewStored := mustTask(t, "reviewer").Attempts[1].Response != nil
			implStored := impl.Attempts[1].Response != nil
			if accepted != nil || !errors.Is(rejected, runs.SessionReviewIsolation) || reviewStored == implStored || (!concurrent && !reviewStored) {
				t.Fatalf("review stored=%t, implementation stored=%t; receipts: %v, %v", reviewStored, implStored, accepted, rejected)
			}
		})
	}
}
