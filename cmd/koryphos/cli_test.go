package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

func TestCommandContract(t *testing.T) {
	f := fixture(t, 3)
	for _, command := range [][]string{{"help"}, {"version"}, {"init"}, {"profiles", "list"}} {
		code, stdout, stderr := invoke(f.terminal, command...)
		if code != 0 || !json.Valid([]byte(stdout)) || stderr != "" {
			t.Fatalf("%v = (%d, %q, %q)", command, code, stdout, stderr)
		}
	}
	config := filepath.Join(f.repo, ".koryphos.toml")
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{{"init"}, {"run", "create", "-limit", "2", "run"}, {"worker", "wait", "run", "task", "-timeout", "0s"}} {
		code, stdout, stderr := invoke(f.terminal, command...)
		if code == 0 || stdout != "" || stderr == "" {
			t.Fatalf("%v = (%d, %q, %q)", command, code, stdout, stderr)
		}
	}
	after, err := os.ReadFile(config)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("init changed existing config: %v", err)
	}
}

func TestDryRunDoesNotDiscloseOrLaunch(t *testing.T) {
	f := fixture(t, 3)
	code, stdout, stderr := invoke(f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-model", "chosen-model", "-dry-run")
	if code != 0 || !strings.Contains(stdout, `"dry_run":true`) || strings.Contains(stdout+stderr, "secret") {
		t.Fatalf("dry run = (%d, %q, %q)", code, stdout, stderr)
	}
	run, err := runs.Load("run")
	if err != nil || len(run.Tasks) != 0 {
		t.Fatalf("dry run changed the ledger: %v, %v", run, err)
	}
	code, stdout, stderr = invoke(f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-mode", "exec")
	if code == 0 || stdout != "" || !strings.Contains(stderr, "exec mode") {
		t.Fatalf("exec = (%d, %q, %q)", code, stdout, stderr)
	}
	start := []string{"worker", "start", "run", "task", "-brief", f.brief, "-dry-run"}
	for _, overrides := range [][]string{
		{"-mode", "exec", "-worker-mode", "interactive"},
		{"-worker-mode", "interactive", "-mode", "exec"},
	} {
		code, stdout, stderr := invoke(f.terminal, append(start, overrides...)...)
		if code != 0 || !strings.Contains(stdout, `"mode":"interactive"`) || stderr != "" {
			t.Errorf("mode override %v = (%d, %q, %q)", overrides, code, stdout, stderr)
		}
	}
	code, stdout, stderr = invoke(f.terminal, append(start, "-mode", "interactive", "-worker-mode", "exec")...)
	if code == 0 || stdout != "" || !strings.Contains(stderr, "exec mode") {
		t.Errorf("effective worker exec = (%d, %q, %q)", code, stdout, stderr)
	}
}

func TestStartReportReview(t *testing.T) {
	f := fixture(t, 3)
	terminal := transport.Terminal{ID: "terminal", Tab: "tab", Pane: "pane", Status: "idle", State: "idle", Sequence: "1"}
	f.terminal.start = func(_, pane, _, dir, _ string, argv []string) (transport.Terminal, error) {
		task := mustTask(t, "task")
		requireSameDirectory(t, dir, f.repo)
		if task.State != "reserved" || len(task.Terminal) != 0 || pane != "pane_fixture" {
			t.Fatalf("launch with invalid reservation: %+v, %s, %s", task, pane, dir)
		}
		command := strings.Join(argv, " ")
		if !strings.Contains(command, "worker-model") || strings.Contains(command, "invocation-model") || strings.Contains(command, "secret prompt") {
			t.Fatalf("unexpected launch argv: %v", argv)
		}
		return terminal, nil
	}
	f.terminal.inspect = echoTerminal
	f.terminal.send = func(observed transport.Terminal, brief string, timeout time.Duration) (transport.Terminal, error) {
		task := mustTask(t, "task")
		record, err := recordedTerminal(task)
		if err != nil || record.ID != terminal.ID || record.Dispatch != sending || task.State != "uncertain" {
			t.Fatalf("submission intent was not durable: %+v (%v)", task, err)
		}
		if timeout != readinessTimeout || record.BaselineState != "idle" || record.BaselineSequence != "1" || !sameTerminal(terminal, observed) ||
			!strings.Contains(brief, "engentic-engineer skill") || !strings.Contains(brief, "engineer workflow") ||
			!strings.HasSuffix(brief, "secret prompt\n") {
			t.Fatalf("invalid submission: %v, %q, %v", observed, brief, timeout)
		}
		return observed, nil
	}
	f.terminal.read = func(transport.Terminal) (string, error) { return "MANAGER: DONE", nil }
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief,
		"-model", "invocation-model", "-worker-model", "worker-model", "-skill", "engentic-engineer", "-workflow", "engineer")
	mustInvoke(t, f.terminal, "worker", "inspect", "run", "task")
	code, _, _ := invoke(f.terminal, "worker", "review", "run", "task", "-revision", f.revision)
	if code == 0 {
		t.Fatal("terminal screen authorized review without a report")
	}
	code, _, _ = invoke(f.terminal, "worker", "start", "run", "dependent", "-brief", f.brief, "-after", "task")
	if code == 0 {
		t.Fatal("unreviewed task released dependency")
	}

	if code, _, _ := invoke(f.terminal, "worker", "report", "run", "task", "-file", f.brief); code == 0 {
		t.Fatal("report accepted a turn that had not started")
	}
	f.terminal.inspect = doneTerminal
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief)
	mustInvoke(t, f.terminal, "worker", "review", "run", "task", "-revision", f.revision)
	if task := mustTask(t, "task"); task.State != "reviewed" || task.Reviewed != f.revision {
		t.Fatalf("review evidence missing: %+v", task)
	}
	f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
		return transport.Terminal{ID: "dependent-terminal", Status: "blocked"}, nil
	}
	checkWorkerResult(t, f.terminal, 3, "dependent", "dialog", "worker", "start", "run", "dependent", "-brief", f.brief, "-after", "task")
	f.git(t, "commit", "--allow-empty", "-m", "New revision")
	mustInvoke(t, f.terminal, "resume", "run")
	if task := mustTask(t, "task"); task.State != "stale" {
		t.Fatalf("changed reviewed Git revision remained valid: %+v", task)
	}
	if task := mustTask(t, "dependent"); task.State != "stale" {
		t.Fatalf("Git change did not invalidate dependent: %+v", task)
	}
}

func TestWorkerPinnedDirectoryAtLaunch(t *testing.T) {
	f := fixture(t, 3)
	original, moved, held := filepath.Join(t.TempDir(), "original"), filepath.Join(t.TempDir(), "moved"), filepath.Join(t.TempDir(), "held")
	f.git(t, "worktree", "add", "-b", "worker", original)
	f.git(t, "worktree", "add", "-b", "held", held)
	if _, err := runs.Create("other", f.repo, 1); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ready")
	finished := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, err := runs.ExecuteCommand(ctx, "other", runs.CommandRequest{
			ID: "gate", Tree: held, Revision: f.revision, Authorized: true, Timeout: 20 * time.Second,
			Args: []string{"/bin/sh", "-c", `/usr/bin/touch "$1"; exec /bin/sleep 20`, "sh", marker},
		})
		finished <- err
	}()
	defer func() {
		cancel()
		if err := <-finished; err != nil {
			t.Error(err)
		}
	}()
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("competing command did not start")
		}
	}
	f.terminal.start = func(name, pane, _, dir, _ string, argv []string) (transport.Terminal, error) {
		f.git(t, "worktree", "move", original, moved)
		f.git(t, "worktree", "move", held, original)
		requireSameDirectory(t, dir, moved)
		if len(argv) < 3 || argv[1] != "-C" || argv[2] != "." {
			t.Fatalf("Codex did not receive -C .: %q", argv)
		}
		cmd := exec.Command("/bin/sh", "-c", `test "$1" -ef "$2"`, "sh", argv[2], moved)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("relative harness path did not resolve to the moved checkout: %v (%s)", err, out)
		}
		return transport.Terminal{ID: "terminal", Name: name, Pane: pane, Status: "blocked", Kind: "trust"}, nil
	}
	checkWorkerResult(t, f.terminal, 3, "task", "trust",
		"worker", "start", "run", "task", "-brief", f.brief, "-tree", original)
}

func requireSameDirectory(t *testing.T, path, want string) {
	t.Helper()
	gotInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	wantInfo, err := os.Stat(want)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(gotInfo, wantInfo) {
		t.Fatalf("launch directory %q does not identify %q", path, want)
	}
}

func TestAntigravityWorkerLifecycle(t *testing.T) {
	f := fixture(t, 6)
	const model = "gemini-4-neon-xhigh"
	write := func(path, text string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	agy := filepath.Join(strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0], "agy")
	write(filepath.Join(f.repo, ".koryphos.toml"), "[profiles.neon]\nharness='antigravity'\nmodel='"+model+"'\nconcurrency=6\n", 0600)
	worktree := filepath.Join(filepath.Dir(f.repo), "research")
	f.git(t, "worktree", "add", "-b", "research", worktree)
	start := []string{"worker", "start", "run", "task", "-brief", f.brief, "-profile", "neon", "-tree", worktree}

	f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
		t.Fatal("worker launched before its model was verified")
		return transport.Terminal{}, nil
	}
	write(agy, "#!/bin/sh\nexit 1\n", 0700)
	mustInvoke(t, f.terminal, append(start, "-dry-run")...)
	if code, _, stderr := invoke(f.terminal, start...); code != 1 || !strings.Contains(stderr, "cannot verify Antigravity model") {
		t.Fatalf("catalog refusal = %d, %q", code, stderr)
	}
	run, err := runs.Load("run")
	if err != nil || len(run.Tasks) != 0 {
		t.Fatalf("model preflight changed ledger: %+v, %v", run, err)
	}

	write(agy, `#!/bin/sh
[ "$*" = '--no-server --output-format json models' ] || exit 99
printf '%s\n' '{"status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"`+model+`"}]}}}'
`, 0700)
	f.terminal.start = func(name, pane, placement, dir, harness string, argv []string) (transport.Terminal, error) {
		requireSameDirectory(t, dir, worktree)
		if pane != "pane_fixture" || placement != "tab" || harness != "antigravity" ||
			argv[0] != agy || argv[2] != "--model" || argv[3] != model || mustTask(t, "task").Access != "write" {
			t.Fatalf("launch = %s %s %s %s %q", pane, placement, dir, harness, argv)
		}
		return transport.Terminal{ID: "terminal", Name: name, Harness: harness, Status: "blocked", Kind: "permission"}, nil
	}
	f.terminal.inspect = echoTerminal
	sends := []string{}
	f.terminal.send = func(observed transport.Terminal, brief string, _ time.Duration) (transport.Terminal, error) {
		sends = append(sends, brief)
		return observed, nil
	}
	checkWorkerResult(t, f.terminal, 3, "task", "permission", start...)
	send := []string{"worker", "send", "run", "task", "-brief", f.brief}
	checkWorkerResult(t, f.terminal, 3, "task", "permission", send...)
	if len(sends) != 0 {
		t.Fatal("sent a brief into a permission dialog")
	}
	f.terminal.inspect = sample{state: "idle", seq: "1"}.observe
	mustInvoke(t, f.terminal, "resume", "run")
	mustInvoke(t, f.terminal, send...)
	if code, _, _ := invoke(f.terminal, send...); code == 0 {
		t.Fatal("duplicate send accepted")
	}
	f.terminal.inspect = sample{state: "done", seq: "3"}.observe
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
	assertMissingResult(t, "worker report -file FILE")

	follow := filepath.Join(filepath.Dir(f.brief), "follow")
	write(follow, "follow-up\n", 0600)
	mustInvoke(t, f.terminal, "worker", "send", "run", "task", "-next", "2", "-brief", follow)
	f.terminal.inspect = sample{state: "done", seq: "6"}.observe
	mustInvoke(t, f.terminal, "resume", "run")
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", follow)
	if len(sends) != 2 || sends[0] != "secret prompt\n" || sends[1] != "follow-up\n" {
		t.Fatalf("sent briefs = %q", sends)
	}
	if task := mustTask(t, "task"); task.State != "reported" || task.Attempt != 2 {
		t.Fatalf("final task = %+v", task)
	}
}

func TestPendingAndConcurrentSend(t *testing.T) {
	t.Run("success", func(t *testing.T) { checkConcurrentSend(t, false) })
	t.Run("timeout", func(t *testing.T) { checkConcurrentSend(t, true) })
}

func checkConcurrentSend(t *testing.T, timeout bool) {
	t.Helper()
	f := fixture(t, 1)
	other := filepath.Join(filepath.Dir(f.repo), "other")
	f.git(t, "worktree", "add", "-b", "other", other)
	terminal := transport.Terminal{ID: "terminal", Workspace: "workspace", Status: "idle", State: "idle", Sequence: "1"}
	f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
		return terminal, nil
	}
	f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
		observed.Status, observed.State = "working", "working"
		return observed, nil
	}
	checkWorkerResult(t, f.terminal, 124, "task", "pending", "worker", "start", "run", "task", "-brief", f.brief)
	if code, _, _ := invoke(f.terminal, "worker", "report", "run", "task", "-file", f.brief); code == 0 {
		t.Error("plain report accepted a pending brief")
	}

	f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
		observed.Workspace = "wrong-workspace"
		return observed, nil
	}
	if code, _, _ := invoke(f.terminal, "worker", "send", "run", "task", "-brief", f.brief); code == 0 {
		t.Fatal("send accepted a mismatched terminal identity")
	}
	if task := mustTask(t, "task"); task.State != "uncertain" || !strings.Contains(task.Blocker, "identity") {
		t.Fatalf("identity mismatch was not recorded: %+v", task)
	}

	f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
		observed.Status = "blocked"
		return observed, nil
	}
	checkWorkerResult(t, f.terminal, 3, "task", "dialog", "worker", "send", "run", "task", "-brief", f.brief)
	if task := mustTask(t, "task"); task.State != "blocked" {
		t.Fatalf("blocked evidence was not persisted: %+v", task)
	}

	f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
		observed.Status = "idle"
		return observed, nil
	}
	f.terminal.start = blockedTestWorker
	entered, release := make(chan struct{}), make(chan struct{})
	f.terminal.send = func(observed transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		select {
		case <-entered:
			t.Error("attempted duplicate submission")
			return observed, context.DeadlineExceeded
		default:
			close(entered)
		}
		<-release
		if timeout {
			return observed, context.DeadlineExceeded
		}
		return observed, nil
	}
	done := make(chan int, 1)
	go func() {
		code, _, _ := invoke(f.terminal, "worker", "send", "run", "task", "-brief", f.brief)
		done <- code
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first submission did not reach transport")
	}
	code, _, _ := invoke(f.terminal, "worker", "send", "run", "task", "-brief", f.brief)
	if reportCode, _, stderr := invoke(f.terminal, "worker", "report", "run", "task", "-file", f.brief); reportCode == 0 || !strings.Contains(stderr, "submission") {
		t.Errorf("report during submission = (%d, %q)", reportCode, stderr)
	}
	if reportCode, _, _ := invoke(f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-confirm-stopped"); reportCode == 0 {
		t.Error("confirmation accepted an idle terminal during submission")
	}
	if startCode, _, stderr := invoke(f.terminal, "worker", "start", "run", "other", "-brief", f.brief, "-tree", other); startCode == 0 || !strings.Contains(stderr, "concurrency limit") {
		t.Errorf("independent start during submission = (%d, %q)", startCode, stderr)
	}
	close(release)
	wantCode := 0
	if timeout {
		wantCode = 3
	}
	if first := <-done; code == 0 || first != wantCode {
		t.Fatalf("concurrent/recovering sends returned %d and %d", code, first)
	}
	if !timeout {
		f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
			observed.Status, observed.State, observed.Sequence = "working", "working", "2"
			return observed, nil
		}
		if code, _, _ := invoke(f.terminal, "worker", "report", "run", "task", "-file", f.brief); code == 0 {
			t.Error("plain report accepted a working terminal with a saved idle record")
		}
		mustInvoke(t, f.terminal, "resume", "run")
		f.terminal.inspect = doneTerminal
		mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief)
		checkWorkerResult(t, f.terminal, 3, "replacement", "dialog", "worker", "start", "run", "replacement", "-brief", f.brief, "-tree", other)
		return
	}
	mustInvoke(t, f.terminal, "resume", "run")
	task := mustTask(t, "task")
	record, err := recordedTerminal(task)
	if err != nil || record.Dispatch != sending || task.State != "uncertain" {
		t.Fatalf("resume discarded submission uncertainty: %+v (%v)", task, err)
	}
	if code, _, _ := invoke(f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-confirm-stopped"); code == 0 {
		t.Error("confirmation accepted an idle terminal after timeout")
	}
	f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
		observed.Status, observed.ID = "exited", "unrelated-terminal"
		return observed, nil
	}
	if code, _, _ := invoke(f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-confirm-stopped"); code == 0 {
		t.Error("confirmation accepted the exit of a different terminal")
	}
	f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
		observed.Status = "exited"
		return observed, nil
	}
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-confirm-stopped")
	task = mustTask(t, "task")
	record, err = recordedTerminal(task)
	if err != nil || record.Status != "exited" || record.Dispatch != stopped || task.State != "reported" {
		t.Fatalf("verified stop did not preserve exit and report: %+v, %+v (%v)", record, task, err)
	}
	checkWorkerResult(t, f.terminal, 3, "replacement", "dialog", "worker", "start", "run", "replacement", "-brief", f.brief, "-tree", other)
}

func TestResumeInterruptedLaunch(t *testing.T) {
	f := fixture(t, 3)
	_, err := runs.Reserve("run", runs.Reservation{
		ID: "crashed", Tree: f.repo, Brief: "brief", Config: json.RawMessage("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, "resume", "run")
	if task := mustTask(t, "crashed"); task.State != "uncertain" || !strings.Contains(task.Blocker, "separate worktree") {
		t.Fatalf("unrecorded launch was not recovered: %+v", task)
	}
}

func TestReportDuringUnresolvedLaunch(t *testing.T) {
	f := fixture(t, 1)
	other := filepath.Join(filepath.Dir(f.repo), "other")
	f.git(t, "worktree", "add", "-b", "other", other)
	entered, release := make(chan struct{}), make(chan struct{})
	f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
		close(entered)
		<-release
		return transport.Terminal{ID: "terminal", Status: "idle", State: "idle", Sequence: "1"}, nil
	}
	f.terminal.inspect = echoTerminal
	f.terminal.send = func(observed transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return observed, nil
	}
	done := make(chan int, 1)
	go func() {
		code, _, _ := invoke(f.terminal, "worker", "start", "run", "task", "-brief", f.brief)
		done <- code
	}()
	defer func() {
		close(release)
		if code := <-done; code != 0 {
			t.Errorf("paused worker start returned %d", code)
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not reach launch")
	}
	mustInvoke(t, f.terminal, "resume", "run")
	if task := mustTask(t, "task"); task.State != "uncertain" || len(task.Terminal) != 0 {
		t.Fatalf("launch was resolved before the terminal returned: %+v", task)
	}
	if code, _, _ := invoke(f.terminal, "worker", "report", "run", "task", "-file", f.brief); code == 0 {
		t.Error("plain report accepted an unresolved launch")
	}
	replacement := f.terminal
	replacement.start = blockedTestWorker
	if code, _, stderr := invoke(replacement, "worker", "start", "run", "other", "-brief", f.brief, "-tree", other); code == 0 || !strings.Contains(stderr, "concurrency limit") {
		t.Errorf("independent start during launch = (%d, %q)", code, stderr)
	}
}

func TestResumeStaleWorkerExit(t *testing.T) {
	t.Run("submitted", func(t *testing.T) { checkStaleWorkerExit(t, false) })
	t.Run("unconfirmed", func(t *testing.T) { checkStaleWorkerExit(t, true) })
}

func checkStaleWorkerExit(t *testing.T, timeout bool) {
	t.Helper()
	f := fixture(t, 1)
	tree := filepath.Join(filepath.Dir(f.repo), "worker")
	f.git(t, "worktree", "add", "-b", "worker", tree)
	f.terminal.start = idleTestWorker
	f.terminal.inspect = echoTerminal
	f.terminal.send = func(observed transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		if timeout {
			return observed, context.DeadlineExceeded
		}
		return observed, nil
	}
	wantCode, wantStaleFrom := 0, "active"
	if timeout {
		wantCode, wantStaleFrom = 3, "uncertain"
	}
	if code, _, stderr := invoke(f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-tree", tree); code != wantCode {
		t.Fatalf("start = (%d, %q), want exit %d", code, stderr, wantCode)
	}
	f.git(t, "-C", tree, "switch", "-c", "different")
	mustInvoke(t, f.terminal, "resume", "run")
	before := mustTask(t, "task")
	if before.State != "stale" || before.StaleFrom != wantStaleFrom || before.StaleReason == "" {
		t.Fatalf("live worker did not become stale: %+v", before)
	}
	f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
		code := 3
		observed.Status, observed.Exit = "exited", &code
		return observed, nil
	}
	mustInvoke(t, f.terminal, "resume", "run")
	task := mustTask(t, "task")
	record, err := recordedTerminal(task)
	if err != nil || record.Status != "exited" || record.Exit == nil || *record.Exit != 3 ||
		task.State != "stale" || task.StaleReason != before.StaleReason || task.Branch != before.Branch {
		t.Fatalf("stale worker lost Git or exit evidence: %+v, %+v (%v)", task, record, err)
	}
	f.terminal.start = blockedTestWorker
	if timeout {
		if code, _, stderr := invoke(f.terminal, "worker", "start", "run", "replacement", "-brief", f.brief); code == 0 || !strings.Contains(stderr, "concurrency limit") {
			t.Fatalf("start before confirming stop = (%d, %q)", code, stderr)
		}
		f.terminal.inspect = func(transport.Terminal, bool) (transport.Terminal, error) {
			return transport.Terminal{}, errors.New("terminal is gone")
		}
		mustInvoke(t, f.terminal, "resume", "run")
		mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-confirm-stopped")
		task = mustTask(t, "task")
		if task.State != "stale" || task.StaleReason != before.StaleReason || task.Report == "" {
			t.Fatalf("confirming a stale worker's stop lost Git evidence or the report: %+v", task)
		}
	}
	checkWorkerResult(t, f.terminal, 3, "replacement", "dialog", "worker", "start", "run", "replacement", "-brief", f.brief)
}

func TestResumeDoesNotReopenFailedWorker(t *testing.T) {
	f := fixture(t, 1)
	f.terminal.start = idleTestWorker
	f.terminal.inspect = echoTerminal
	f.terminal.send = func(observed transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return observed, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief)
	f.terminal.inspect = doneTerminal
	mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
	f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
		code := 7
		observed.Status, observed.Exit = "exited", &code
		return observed, nil
	}
	mustInvoke(t, f.terminal, "resume", "run")
	exited := mustTask(t, "task")
	if exited.State != "failed" {
		t.Fatalf("worker did not fail after verified exit: %+v", exited)
	}
	f.terminal.inspect = func(observed transport.Terminal, _ bool) (transport.Terminal, error) {
		if observed.ID == "terminal" {
			return transport.Terminal{}, errors.New("terminal is gone")
		}
		return observed, nil
	}
	mustInvoke(t, f.terminal, "resume", "run")
	task := mustTask(t, "task")
	if task.State != "failed" || task.Blocker != exited.Blocker || !sameJSON(task.Terminal, exited.Terminal) {
		t.Fatalf("missing terminal undid verified exit: %+v", task)
	}
	f.terminal.start = blockedTestWorker
	checkWorkerResult(t, f.terminal, 3, "replacement", "dialog", "worker", "start", "run", "replacement", "-brief", f.brief)
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief)
}

func idleTestWorker(string, string, string, string, string, []string) (transport.Terminal, error) {
	return transport.Terminal{ID: "terminal", Status: "idle", State: "idle", Sequence: "1"}, nil
}

func blockedTestWorker(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
	return transport.Terminal{ID: name, Status: "blocked"}, nil
}

type testFixture struct {
	repo, brief, revision string
	terminal              terminalAPI
}

var fixtureGit struct {
	sync.Once
	files    fstest.MapFS
	revision string
}

func fixture(t *testing.T, limit int) testFixture {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("CMUX_PANE_ID", "pane_fixture")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	bin := filepath.Join(tmp, "bin")
	repo := filepath.Join(tmp, "repo")
	for _, dir := range []string{bin, repo} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	f := testFixture{repo: root, brief: filepath.Join(tmp, "brief")}
	(&fakeClock{}).install(&f.terminal)
	f.revision = initFixtureGit(t, f)
	if err := os.WriteFile(f.brief, []byte("secret prompt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(f.repo)
	mustInvoke(t, f.terminal, "run", "create", "run", "-limit", strconv.Itoa(limit))
	return f
}

func initFixtureGit(t *testing.T, f testFixture) string {
	t.Helper()
	fixtureGit.Do(func() {
		seedFixture := testFixture{repo: t.TempDir()}
		seedFixture.git(t, "-c", "init.templateDir=", "init", "-b", "fixture")
		seedFixture.git(t, "commit", "--allow-empty", "-m", "Fixture")
		fixtureGit.revision = seedFixture.git(t, "rev-parse", "HEAD")
		// Copy the seed bytes so each test owns its refs, objects and index.
		seed := os.DirFS(filepath.Join(seedFixture.repo, ".git"))
		files := make(fstest.MapFS)
		if err := fs.WalkDir(seed, ".", func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			file := &fstest.MapFile{Mode: info.Mode()}
			if !entry.IsDir() {
				file.Data, err = fs.ReadFile(seed, path)
				if err != nil {
					return err
				}
			}
			files[path] = file
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		fixtureGit.files = files
	})
	if fixtureGit.files == nil {
		t.Fatal("Git fixture initialization failed")
	}
	if err := os.CopyFS(filepath.Join(f.repo, ".git"), fixtureGit.files); err != nil {
		t.Fatal(err)
	}
	return fixtureGit.revision
}

func TestGitFixtureIsolation(t *testing.T) {
	first := fixture(t, 1)
	first.git(t, "commit", "--allow-empty", "-m", "Change first fixture")
	first.git(t, "branch", "only-first")
	t.Run("fresh repository", func(t *testing.T) {
		second := fixture(t, 1)
		if got := second.git(t, "rev-parse", "HEAD"); got != first.revision || got != second.revision {
			t.Fatalf("fresh fixture HEAD = %s, want seed %s", got, first.revision)
		}
		if got := second.git(t, "branch", "--list", "only-first"); got != "" {
			t.Fatalf("first fixture's branch leaked: %s", got)
		}
	})
}

func (f testFixture) git(t *testing.T, args ...string) string {
	t.Helper()
	cmdArgs := []string{"-C", f.repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false"}
	cmd := exec.Command("git", append(cmdArgs, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s (%v)", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func echoTerminal(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
	return terminal, nil
}

type fakeClock struct {
	time time.Time
}

func (c *fakeClock) install(terminal *terminalAPI) {
	terminal.now = func() time.Time { return c.time }
	terminal.sleep = func(d time.Duration) { c.time = c.time.Add(d) }
}

func doneTerminal(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
	terminal.Status, terminal.State, terminal.Sequence = "idle", "done", "2"
	return terminal, nil
}

func invoke(terminal terminalAPI, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := execute(args, &stdout, &stderr, terminal)
	return code, stdout.String(), stderr.String()
}

func mustInvoke(t *testing.T, terminal terminalAPI, args ...string) {
	t.Helper()
	if code, stdout, stderr := invoke(terminal, args...); code != 0 || !json.Valid([]byte(stdout)) || stderr != "" {
		t.Fatalf("%v = (%d, %q, %q)", args, code, stdout, stderr)
	}
}

func checkWorkerResult(t *testing.T, terminal terminalAPI, wantCode int, taskID, reason string, args ...string) {
	t.Helper()
	code, stdout, stderr := invoke(terminal, args...)
	var task runs.Task
	if code != wantCode || json.Unmarshal([]byte(stdout), &task) != nil || task.ID != taskID ||
		strings.TrimSuffix(stderr, "\n") != task.Blocker || strings.Count(stderr, "\n") != 1 || !strings.Contains(stderr, reason) {
		t.Fatalf("%v = (%d, %q, %q), want exit %d and %q on task %s", args, code, stdout, stderr, wantCode, reason, taskID)
	}
	saved := mustTask(t, taskID)
	if task.Blocker != saved.Blocker || !sameJSON(task.Terminal, saved.Terminal) {
		t.Fatalf("command result %+v differs from ledger %+v", task, saved)
	}
}

func mustTask(t *testing.T, id string) *runs.Task {
	t.Helper()
	task, err := loadTask("run", id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestCmuxCommandFixture(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{"timeout", 124},
		{"ambiguous diagnostic", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkCmuxSendError(t, tc.code)
		})
	}
	t.Run("exit before brief without agent row", func(t *testing.T) {
		f := fixture(t, 1)
		file := cmuxSendFixture(t, f, 1)
		t.Setenv("KORY_CLI_TEST_EXIT_WHEN", "before")
		checkWorkerResult(t, systemTerminal, 3, "task", "terminal exited", "worker", "start", "run", "task", "-brief", f.brief)
		if _, err := os.Stat(file + ".brief"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("preflight exit reached cmux send: %v", err)
		}
		mustInvoke(t, systemTerminal, "resume", "run")
		task := mustTask(t, "task")
		record, err := recordedTerminal(task)
		if !strings.Contains(task.Blocker, "report with -confirm-stopped") {
			t.Errorf("preflight exit blocker does not tell how to report: %q", task.Blocker)
		}
		if code, _, stderr := invoke(systemTerminal, "worker", "report", "run", "task", "-file", f.brief); code != 1 || !strings.Contains(stderr, "-confirm-stopped") {
			t.Errorf("plain report for preflight exit = (%d, %q)", code, stderr)
		}
		if err != nil || task.State != "failed" || record.Dispatch != stopped ||
			record.Status != "exited" || record.Exit == nil || *record.Exit != 7 {
			t.Errorf("resume lost preflight exit: %+v (%v)", record, err)
		}
		other := filepath.Join(filepath.Dir(f.repo), "other")
		f.git(t, "worktree", "add", "-b", "other", other)
		replacement := f.terminal
		replacement.start = blockedTestWorker
		if code, _, stderr := invoke(replacement, "worker", "start", "run", "replacement", "-brief", f.brief, "-tree", other); code != 3 {
			t.Errorf("preflight exit kept the slot: (%d, %q)", code, stderr)
		}
		mustInvoke(t, systemTerminal, "worker", "report", "run", "task", "-file", f.brief, "-confirm-stopped")
		record, err = recordedTerminal(mustTask(t, "task"))
		if err != nil || record.Turn != notStarted {
			t.Errorf("confirming a preflight exit changed the turn: %+v (%v)", record, err)
		}
	})
}

func TestWaitExitWithoutAgentRow(t *testing.T) {
	f := fixture(t, 1)
	file := cmuxSendFixture(t, f, 0)
	terminal := systemTerminal
	mustInvoke(t, terminal, "worker", "start", "run", "task", "-brief", f.brief)

	clock := &fakeClock{}
	clock.install(&terminal)
	terminal.sleep = func(d time.Duration) {
		if !clock.time.IsZero() || d != time.Second {
			t.Fatalf("wait slept again after the exit, or slept for %v", d)
		}
		if err := os.WriteFile(file+".brief.gone", nil, 0600); err != nil {
			t.Fatal(err)
		}
		clock.time = clock.time.Add(d)
	}
	checkWorkerResult(t, terminal, 3, "task", "terminal exited", "worker", "wait", "run", "task", "-timeout", "10m")
	if elapsed := clock.time.Sub(time.Time{}); elapsed != time.Second {
		t.Fatalf("wait returned after %v, want one poll interval", elapsed)
	}

	task := mustTask(t, "task")
	record, err := recordedTerminal(task)
	if err != nil || task.State != "failed" || record.Dispatch != submitted || record.Turn != ended ||
		record.Status != "exited" || record.Exit == nil || *record.Exit != 0 {
		t.Fatalf("wait did not preserve the exit: %+v, %+v (%v)", task, record, err)
	}
	if data, err := os.ReadFile(file + ".brief"); err != nil || string(data) != "secret prompt\n" {
		t.Fatalf("submission = %q (%v), want one brief", data, err)
	}
}

func TestWaitShowsStructuredQueryFailure(t *testing.T) {
	f := fixture(t, 1)
	cmuxSendFixture(t, f, 0)
	terminal := systemTerminal
	mustInvoke(t, terminal, "worker", "start", "run", "task", "-brief", f.brief)

	clock := &fakeClock{}
	clock.install(&terminal)
	t.Setenv("KORY_CLI_TEST_STATUS_FAILURE", "1")
	checkWorkerResult(t, terminal, 3, "task", "socket.unavailable: connection refused", "worker", "wait", "run", "task", "-timeout", "10m")
	if elapsed := clock.time.Sub(time.Time{}); elapsed != 2*time.Second {
		t.Fatalf("query failures returned after %v, want two poll intervals", elapsed)
	}
}

func TestInspectMakesOneObservation(t *testing.T) {
	f := fixture(t, 1)
	file := cmuxSendFixture(t, f, 0)
	mustInvoke(t, systemTerminal, "worker", "start", "run", "task", "-brief", f.brief)

	code, stdout, stderr := invoke(systemTerminal, "worker", "inspect", "run", "task")
	var result struct{ Screen string }
	if code != 0 || stderr != "" || json.Unmarshal([]byte(stdout), &result) != nil || result.Screen != "visible worker screen" {
		t.Fatalf("inspect = (%d, %q, %q)", code, stdout, stderr)
	}
	checks, err := os.ReadFile(file + ".name.status")
	if err != nil || string(checks) != "xx" {
		t.Fatalf("want one status query per start and inspect, got %q (%v)", checks, err)
	}
}

func cmuxSendFixture(t *testing.T, f testFixture, sendCode int) string {
	t.Helper()
	file := filepath.Join(filepath.Dir(f.brief), "cmux-fixture")
	const fake = `#!/bin/sh
if [ "$1" = "--version" ]; then
	printf '%s\n' 'cmux fixture'
	exit 0
fi
case "$2 $3" in
	'agent start')
		[ "$5 $6" = "--pane pane_fixture" ] || exit 2
		printf '%s' "$4" > "$KORY_CLI_TEST_NAME"
		printf '{"terminal_id":"term_fixture","tab_id":"tab_fixture","pane_id":"pane_fixture","workspace_id":"workspace_fixture","state":"started"}\n'
		;;
	'terminal list')
		[ -f "$KORY_CLI_TEST_NAME" ] || { echo "[]"; exit 0; }
		if [ "$KORY_CLI_TEST_EXIT_WHEN" = before ] || [ -f "$KORY_CLI_TEST_SUBMISSION.gone" ]; then
			printf '[]\n'
			exit 0
		fi
		name=$(/bin/cat "$KORY_CLI_TEST_NAME")
		printf '[{"terminal":"term_fixture","tab_id":"tab_fixture","pane_id":"pane_fixture","workspace_id":"workspace_fixture","name":"%s","harness":"codex","status":"idle"}]\n' "$name"
		;;
	'terminal term_fixture')
		case "$4" in
			show)
                if [ "$KORY_CLI_TEST_EXIT_WHEN" = closed ]; then
                    printf '{"id":"term_fixture","running":true,"lifecycle":"running","tab_id":null,"tab_ids":[]}\n'
                    exit 0
                fi
				if [ "$KORY_CLI_TEST_EXIT_WHEN" = missing ]; then
					printf '%s\n' '{"code":"selector.not_found"}' >&2
					exit 1
				fi
				if [ "$KORY_CLI_TEST_EXIT_WHEN" = before ]; then
					printf '{"id":"term_fixture","tab_id":"tab_fixture","running":false,"lifecycle":"exited","exit":{"outcome":{"code":7,"kind":"exit"}}}\n'
					exit 0
				fi
				if [ -f "$KORY_CLI_TEST_SUBMISSION.gone" ]; then
					printf '{"id":"term_fixture","tab_id":"tab_fixture","running":false,"lifecycle":"exited","exit":{"outcome":{"code":0,"kind":"exit"}}}\n'
					exit 0
				fi
				printf '{"id":"term_fixture","tab_id":"tab_fixture","running":true}\n'
				;;
			status)
				printf x >> "$KORY_CLI_TEST_NAME.status"
				if [ "$KORY_CLI_TEST_STATUS_FAILURE" = 1 ]; then
					printf '%s\n' '{"code":"socket.unavailable","message":"connection\nrefused"}'
					exit 1
				fi
				if [ -f "$KORY_CLI_TEST_SUBMISSION" ]; then
					printf '[{"app":"codex","state":"working","updated_seq":"2"}]\n'
				else
					printf '[{"app":"codex","state":"idle","updated_seq":"1"}]\n'
				fi
				;;
			screen)
				[ "$5" = read ] || exit 2
				printf '%s\n' '{"text":"visible worker screen"}'
				;;
			send)
				/bin/cat >> "$KORY_CLI_TEST_SUBMISSION"
				if [ "$KORY_CLI_TEST_EXIT" = 0 ]; then
					printf '{"sent":true,"terminal":"term_fixture","wait":"none"}\n'
				elif [ "$KORY_CLI_TEST_EXIT" = 1 ]; then
					printf '%s\n' 'debug output mentioned agent.waiting_for_input after sending' >&2
				fi
				exit "$KORY_CLI_TEST_EXIT"
				;;
			*) exit 2 ;;
		esac
		;;
	*) exit 2 ;;
esac
`
	if err := os.WriteFile(file, []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CMUX_TUI_CLI", file)
	t.Setenv("KORY_CLI_TEST_NAME", file+".name")
	t.Setenv("KORY_CLI_TEST_SUBMISSION", file+".brief")
	t.Setenv("KORY_CLI_TEST_EXIT", strconv.Itoa(sendCode))
	t.Setenv("KORY_CLI_TEST_EXIT_WHEN", "")
	t.Setenv("KORY_CLI_TEST_STATUS_FAILURE", "")
	return file
}

func checkCmuxSendError(t *testing.T, wantCode int) {
	t.Helper()
	f := fixture(t, 3)
	file := cmuxSendFixture(t, f, wantCode)
	mustInvoke(t, systemTerminal, "doctor")
	code, stdout, stderr := invoke(systemTerminal, "worker", "start", "run", "task", "-brief", f.brief)
	if code != 3 || !json.Valid([]byte(stdout)) || !strings.Contains(stderr, "submission is unconfirmed") {
		t.Errorf("cmux send error = (%d, %q, %q), want exit 3 with task and uncertainty", code, stdout, stderr)
	}
	if code, _, _ := invoke(systemTerminal, "worker", "send", "run", "task", "-brief", f.brief); code == 0 {
		t.Error("ambiguous submission allowed a retry")
	}
	submission, err := os.ReadFile(file + ".brief")
	if err != nil || string(submission) != "secret prompt\n" {
		t.Fatalf("fixture submission = %q (%v)", submission, err)
	}
	record, err := recordedTerminal(mustTask(t, "task"))
	if err != nil || record.Dispatch != sending || record.Status != "unknown" {
		t.Fatalf("cmux send error lost uncertainty: %+v (%v)", record, err)
	}
}
