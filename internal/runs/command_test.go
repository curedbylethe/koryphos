package runs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestNativeCommandReplacementRefs(t *testing.T) {
	repo := testRepo(t)
	run := testRun(t, repo, 1)
	request := nativeRequest(t, "original", repo, "/usr/bin/true")
	originalTree := testGit(t, repo, "rev-parse", "HEAD^{tree}")
	if _, err := ExecuteCommand(t.Context(), run.ID, request); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tracked"), []byte("different contents"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "add", "tracked")
	testGit(t, repo, "commit", "-m", "different tree")
	replacement := testGit(t, repo, "rev-parse", "HEAD")
	testGit(t, repo, "reset", "--hard", request.Revision)
	testGit(t, repo, "replace", request.Revision, replacement)
	testGit(t, repo, "read-tree", "--reset", "-u", replacement)
	if tree, err := commandGit(t.Context(), repo, "rev-parse", "HEAD^{tree}"); err != nil || tree != originalTree {
		t.Errorf("strict probe resolved replacement tree: %q, %v", tree, err)
	}
	if _, err := AcceptCommand(run.ID, request.ID, request.Revision); err == nil {
		t.Error("accepted evidence with a substituted Git tree")
	}
	request.ID = "substituted"
	if _, err := reserveCommand(t.Context(), run.ID, request); err == nil {
		t.Error("reserved a command with a substituted Git tree")
	}
	testGit(t, repo, "read-tree", "--reset", "-u", originalTree)
	if _, err := reserveCommand(t.Context(), run.ID, request); err == nil || !strings.Contains(err.Error(), "Git replacement refs") {
		t.Errorf("clean checkout with replacement refs: %v", err)
	}
	// After removing the replacement ref, the original evidence is still usable.
	testGit(t, repo, "replace", "-d", request.Revision)
	testGit(t, repo, "reset", "--hard", request.Revision)
	if t.Failed() {
		return
	}
	if _, err := AcceptCommand(run.ID, "original", request.Revision); err != nil {
		t.Fatal(err)
	}
}

func TestNativeCommandMovedOwnership(t *testing.T) {
	for _, owner := range []string{"worker", "command"} {
		t.Run(owner, func(t *testing.T) {
			repo := testRepo(t)
			root := t.TempDir()
			original, moved := filepath.Join(root, "original"), filepath.Join(root, "moved")
			testGit(t, repo, "worktree", "add", "-b", "holder", original)
			run := testRun(t, repo, 1)
			other := anotherRun(t, "other", repo, 1)
			if owner == "command" {
				request := nativeRequest(t, "holder", original, "/usr/bin/true")
				if _, err := reserveCommand(t.Context(), run.ID, request); err != nil {
					t.Fatal(err)
				}
			} else {
				reserveTask(t, run.ID, "holder", original)
			}
			testGit(t, repo, "worktree", "move", original, moved)
			request := nativeRequest(t, "gate", moved, "/usr/bin/true")
			_, err := reserveCommand(t.Context(), other.ID, request)
			if err == nil || !strings.Contains(err.Error(), "holds its worktree") {
				t.Fatalf("command admission at moved worktree: %v", err)
			}
			_, err = Reserve(other.ID, Reservation{ID: "worker", Tree: moved})
			if err == nil || !strings.Contains(err.Error(), "holds its worktree") {
				t.Fatalf("worker admission at moved worktree: %v", err)
			}
			request.Tree = repo
			if _, err := reserveCommand(t.Context(), other.ID, request); err != nil {
				t.Fatalf("unrelated directory blocked by missing holder path: %v", err)
			}
			updateRun(t, run.ID, func(run *Run) error {
				run.Tasks["holder"].TreeIdentity = worktreeIdentity{} // Model a legacy ledger.
				return nil
			})
			_, err = Reserve(other.ID, Reservation{ID: "legacy", Tree: moved})
			if err == nil || !strings.Contains(err.Error(), "cannot establish worktree identity") {
				t.Fatalf("worker admission with unresolved legacy holder: %v", err)
			}
			if err := os.Mkdir(original, 0700); err != nil {
				t.Fatal(err)
			}
			_, err = Reserve(other.ID, Reservation{ID: "legacy", Tree: moved})
			if err == nil || !strings.Contains(err.Error(), "cannot establish worktree identity") {
				t.Fatalf("worker admission with recreated legacy path: %v", err)
			}
			testGit(t, repo, "worktree", "add", "-b", "replacement", original)
			_, err = Reserve(other.ID, Reservation{ID: "legacy", Tree: moved})
			if err == nil || !strings.Contains(err.Error(), "cannot establish worktree identity") {
				t.Fatalf("worker admission with a different branch at the legacy path: %v", err)
			}
			testGit(t, repo, "worktree", "remove", original)
			testGit(t, repo, "worktree", "add", "--force", original, "holder")
			_, err = Reserve(other.ID, Reservation{ID: "legacy", Tree: moved})
			if err == nil || !strings.Contains(err.Error(), "cannot establish worktree identity") {
				t.Fatalf("worker admission with an ambiguous legacy branch: %v", err)
			}
			if owner == "worker" {
				testGit(t, moved, "switch", "-c", "moved")
				third := anotherRun(t, "third", repo, 1)
				request := nativeRequest(t, "gate", moved, "/usr/bin/true")
				_, err := reserveCommand(t.Context(), third.ID, request)
				requireHolder(t, err, run.ID, "holder", "reserved")
			}
		})
	}
}

func TestNativeCommandReplacementBeforeSpawn(t *testing.T) {
	repo := testRepo(t)
	root := t.TempDir()
	original, moved := filepath.Join(root, "original"), filepath.Join(root, "moved")
	testGit(t, repo, "worktree", "add", "-b", "holder", original)
	run := testRun(t, repo, 1)
	other := anotherRun(t, "other", repo, 1)
	request := nativeRequest(t, "holder", original, "/usr/bin/true")
	reserved, err := reserveCommand(t.Context(), run.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	task := reserved.Tasks[request.ID]
	cwd := testCommandDirectory(t, task)
	if err := task.VerifyWorkerDirectory(cwd); err != nil {
		t.Fatal(err)
	}
	if _, err := probeCommand(t.Context(), reserved, task); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "worktree", "move", original, moved)
	testGit(t, repo, "worktree", "add", "-b", "replacement", original)
	if err := task.VerifyWorkerDirectory(cwd); err == nil {
		t.Fatal("worker launch accepted a substituted worktree")
	}
	testGit(t, original, "commit", "--allow-empty", "-m", "replacement revision")
	replacement := nativeRequest(t, "replacement", original, "/usr/bin/true")
	_, err = reserveCommand(t.Context(), other.ID, replacement)
	requireHolder(t, err, run.ID, task.ID, "uncertain")
	result := task.Command.Execution
	streams, stopped := runCommandProcess(t.Context(), run.ID, task, request, cwd, testCommandExecutable(t, request.Args[0]), t.TempDir(), &result)
	if len(streams) != 0 || !stopped || result.Failure != "preflight" || task.Command.PID != 0 {
		t.Fatalf("replaced directory reached spawn: %+v, PID %d", result, task.Command.PID)
	}
}

func TestNativeCommandPinnedDirectoryAcrossSpawn(t *testing.T) {
	root := t.TempDir()
	original, moved := filepath.Join(root, "original"), filepath.Join(root, "moved")
	writeMarker := func(value string) {
		t.Helper()
		if err := os.Mkdir(original, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(original, "marker"), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(original, "check"), []byte("#!/bin/sh\nprintf '"+value+":'\n/bin/cat marker\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeMarker("original")
	identity, err := identifyWorktree(original)
	if err != nil {
		t.Fatal(err)
	}
	task := &Task{Tree: original, TreeIdentity: identity}
	cwd := testCommandDirectory(t, task)
	dir, err := commandDirectory(task, cwd)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), filepath.Join(original, "check"))
	cmd.Dir = dir
	program := testCommandExecutable(t, cmd.Path)
	if err := pinCommandExecutable(cmd, program); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(original, moved); err != nil {
		t.Fatal(err)
	}
	writeMarker("replacement")
	if err := pinCommandExecutable(exec.Command(filepath.Join(original, "check")), program); err == nil {
		t.Fatal("preflight accepted a substituted program")
	}
	if output, err := cmd.Output(); err != nil || string(output) != "original:original" {
		t.Fatalf("spawn used the wrong program or directory: %q, %v", output, err)
	}
}

func TestNativeCommandPinnedBinaryAcrossSpawn(t *testing.T) {
	const child = "KORYPHOS_TEST_PRINT_ARGV0"
	if os.Getenv(child) == "1" {
		_, _ = os.Stdout.WriteString(os.Args[0])
		os.Exit(0)
	}
	bin := filepath.Join(testRepo(t), "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	binary, replacement := filepath.Join(bin, "check"), filepath.Join(bin, "replacement")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replacement, []byte("#!/bin/sh\nprintf replacement\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestNativeCommandPinnedBinaryAcrossSpawn$")
	cmd.Env = append(os.Environ(), child+"=1",
		"GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	if err := pinCommandExecutable(cmd, testCommandExecutable(t, binary)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(binary, filepath.Join(bin, "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, binary); err != nil {
		t.Fatal(err)
	}
	if output, err := cmd.Output(); err != nil || string(output) != binary {
		t.Fatalf("pinned binary output = %q, %v; want original argv[0] %q", output, err, binary)
	}
}

func testCommandExecutable(t *testing.T, path string) *os.File {
	t.Helper()
	program, err := openCommandExecutable(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { program.Close() })
	return program
}

func testCommandDirectory(t *testing.T, task *Task) *os.File {
	t.Helper()
	dir, err := openCommandDirectory(task)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dir.Close() })
	return dir
}

func TestNativeCommandSupervisionDuringLedgerContention(t *testing.T) {
	for _, failure := range []string{"timeout", "cancelled"} {
		t.Run(failure, func(t *testing.T) {
			repo := testRepo(t)
			run := testRun(t, repo, 1)
			home := t.TempDir()
			pidFile := filepath.Join(home, "pid")
			request := nativeRequest(t, "contended", repo, "/bin/sh", "-c",
				`printf '%s\n' "$$" > "$1"; trap '' TERM; exec /bin/sleep 20`, "sh", pidFile)
			if failure == "timeout" {
				request.Timeout = time.Second
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reserved, err := reserveCommand(ctx, run.ID, request)
			if err != nil {
				t.Fatal(err)
			}
			task := reserved.Tasks[request.ID]
			cwd := testCommandDirectory(t, task)
			program := testCommandExecutable(t, request.Args[0])
			lock, err := lockRun(run.dir)
			if err != nil {
				t.Fatal(err)
			}
			result := task.Command.Execution
			finished := make(chan bool, 1)
			go func() {
				_, stopped := runCommandProcess(ctx, run.ID, task, request, cwd, program, home, &result)
				finished <- stopped
			}()
			defer func() {
				lock.Close()
				cancel()
				if stopped := <-finished; !t.Failed() && (!stopped || result.Failure != failure || result.Cleanup != "confirmed") {
					t.Errorf("execution after releasing ledger lock: %+v", result)
				}
			}()
			var pid int
			deadline := time.Now().Add(3 * time.Second)
			for pid <= 1 && time.Now().Before(deadline) {
				if data, err := os.ReadFile(pidFile); err == nil {
					pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
				}
				time.Sleep(10 * time.Millisecond)
			}
			if pid <= 1 {
				t.Fatal("command did not launch under contention")
			}
			if failure == "cancelled" {
				cancel()
			}
			deadline = time.Now().Add(3 * time.Second)
			for !commandGroupGone(pid) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if !commandGroupGone(pid) {
				t.Fatalf("process group %d survived %s while run.lock was held", pid, failure)
			}
		})
	}
}

func TestNativeCommandPIDPublicationFailure(t *testing.T) {
	repo := testRepo(t)
	run := testRun(t, repo, 1)
	request := nativeRequest(t, "unpublished", repo, "/bin/sleep", "20")
	reserved, err := reserveCommand(t.Context(), run.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(run.dir, "run.lock")
	if err := os.Chmod(lockPath, 0644); err != nil {
		t.Fatal(err)
	}
	task := reserved.Tasks[request.ID]
	cwd := testCommandDirectory(t, task)
	result := task.Command.Execution
	streams, stopped := runCommandProcess(t.Context(), run.ID, task, request, cwd, testCommandExecutable(t, request.Args[0]), t.TempDir(), &result)
	if err := os.Chmod(lockPath, 0600); err != nil {
		t.Fatal(err)
	}
	finished, err := finishCommand(run.ID, task, result, streams)
	if err != nil {
		t.Fatal(err)
	}
	evidence := finished.Command
	if !stopped || finished.State != "uncertain" || evidence.Execution.Failure != "supervisor" ||
		evidence.Execution.Cleanup != "uncertain" || !commandGroupGone(evidence.PID) {
		t.Fatalf("failed PID publication = %s, %+v", finished.State, evidence)
	}
}

func nativeRequest(t *testing.T, id, tree string, args ...string) CommandRequest {
	t.Helper()
	return CommandRequest{
		ID: id, Tree: tree, Revision: testGit(t, tree, "rev-parse", "HEAD"),
		Timeout: 5 * time.Second, Authorized: true, Args: args,
	}
}

func TestNativeCommandOwnershipAndRecovery(t *testing.T) {
	repo := testRepo(t)
	commandTree := filepath.Join(t.TempDir(), "gate")
	testGit(t, repo, "worktree", "add", "-b", "gate", commandTree)
	r := testRun(t, repo, 1)
	other := anotherRun(t, "other", repo, 1)
	request := nativeRequest(t, "gate", commandTree, "/bin/sleep", "20")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(commandTree, alias); err != nil {
		t.Fatal(err)
	}
	// A cross-run read-only worker still excludes a command on this tree.
	_, err := Reserve(other.ID, Reservation{ID: "reader", Tree: alias, Config: []byte(codexReader)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteCommand(t.Context(), r.ID, request); err == nil || !strings.Contains(err.Error(), "holds its worktree") {
		t.Fatalf("command conflicted with reader: %v", err)
	}
	updateRun(t, other.ID, func(r *Run) error { return r.Retire("reader", "stopped") })

	// Simulate a supervisor losing its ledger update after publishing intent.
	// Keep the lock held while probing recovery to model the launch window.
	_, lock, err := lockCommand(r.ID, request.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := reserveCommand(t.Context(), r.ID, request); err != nil {
		t.Fatal(err)
	}
	reserveTask(t, r.ID, "worker", repo)
	if _, err := RecoverCommand(r.ID, request.ID, "checked", true); err == nil {
		t.Fatal("live supervisor lock allowed recovery")
	}
	if _, err := Reserve(other.ID, Reservation{ID: "reader2", Tree: alias, Config: []byte(codexReader)}); err == nil {
		t.Fatal("reader acquired an uncertain command's worktree")
	}
	competing := nativeRequest(t, "another", repo, "/usr/bin/true")
	if _, err := ExecuteCommand(t.Context(), r.ID, competing); err == nil || !strings.Contains(err.Error(), "command slot") {
		t.Fatalf("second command bypassed per-run slot: %v", err)
	}
	competing.Tree = alias
	if _, err := ExecuteCommand(t.Context(), other.ID, competing); err == nil || !strings.Contains(err.Error(), "holds its worktree") {
		t.Fatalf("cross-run command bypassed worktree lock: %v", err)
	}

	// Simulate the stronger recovery claim with a recorded, still-live group.
	cmd := exec.Command("/bin/sleep", "20")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	updateRun(t, r.ID, func(r *Run) error {
		r.Tasks[request.ID].Command.PID = cmd.Process.Pid
		r.Tasks[request.ID].State = "active"
		return nil
	})
	lock.Close()
	if _, err := RecoverCommand(r.ID, request.ID, "checked", true); err == nil {
		t.Fatal("confirmed-stopped recovery accepted a live group")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if _, err := RecoverCommand(r.ID, request.ID, "checked", false); err == nil {
		t.Fatal("recovery accepted without explicit confirmation")
	}
	recovered, err := RecoverCommand(r.ID, request.ID, "group stopped", true)
	if err != nil || recovered.State != "failed" || recovered.Command.Execution.Failure != "unknown" {
		t.Fatalf("recovery = %+v, %v", recovered, err)
	}
	if _, err := ExecuteCommand(t.Context(), r.ID, request); err == nil {
		t.Fatal("recovered task ID was replayed")
	}
	request.ID, request.Args = "fresh", []string{"/usr/bin/true"}
	finished, err := ExecuteCommand(t.Context(), r.ID, request)
	if err != nil || finished.State != "completed" {
		t.Fatalf("full worker pool prevented independent execution: %+v, %v", finished, err)
	}
}

func TestNativeCommandDependencyEvidence(t *testing.T) {
	repo := testRepo(t)
	gate := filepath.Join(t.TempDir(), "gate")
	testGit(t, repo, "worktree", "add", "-b", "gate", gate)
	r := testRun(t, repo, 2)
	worker := reserveTask(t, r.ID, "worker", repo)
	// Worker entries use the legacy encoding without a command field.
	loaded, err := Load(r.ID)
	if err != nil || loaded.Tasks[worker.ID].Command != nil || !loaded.Tasks[worker.ID].holdsSlot() {
		t.Fatalf("old worker ledger = %+v, %v", loaded, err)
	}
	request := nativeRequest(t, "gate", gate, "/usr/bin/true")
	request.Deps = []string{worker.ID}
	if _, err := ExecuteCommand(t.Context(), r.ID, request); err == nil {
		t.Fatal("command accepted an unreviewed worker")
	}
	reviewTask(t, r.ID, worker.ID, request.Revision)
	testGit(t, repo, "commit", "--allow-empty", "-m", "worker moved")
	if _, err := ExecuteCommand(t.Context(), r.ID, request); err == nil {
		t.Fatal("command accepted stale worker evidence")
	}
	testGit(t, repo, "reset", "--hard", request.Revision)
	finished, err := ExecuteCommand(t.Context(), r.ID, request)
	if err != nil || finished.State != "completed" {
		t.Fatalf("command = %+v, %v", finished, err)
	}
	dependent := Reservation{ID: "dependent", Tree: repo, Deps: []string{request.ID}}
	if _, err := Reserve(r.ID, dependent); err == nil {
		t.Fatal("worker accepted successful command before explicit acceptance")
	}
	dirty := filepath.Join(gate, "untracked")
	if err := os.WriteFile(dirty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptCommand(r.ID, request.ID, request.Revision); err == nil {
		t.Fatal("dirty command evidence was accepted")
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptCommand(r.ID, request.ID, request.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := Reserve(r.ID, dependent); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dirty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	dependent.ID = "dirty"
	if _, err := Reserve(r.ID, dependent); err == nil {
		t.Fatal("worker accepted dirty command evidence")
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	testGit(t, gate, "commit", "--allow-empty", "-m", "gate moved")
	dependent.ID = "stale"
	if _, err := Reserve(r.ID, dependent); err == nil {
		t.Fatal("worker accepted stale command revision")
	}
}

func TestNativeCommandProcessBoundaries(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 1)
	program := filepath.Join(t.TempDir(), "invalid-executable")
	if err := os.WriteFile(program, []byte("touch implicit-shell-ran"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, failure string
		args        []string
		timeout     time.Duration
		exit        int
		signal      int
	}{
		{id: "spawn", args: []string{program}, failure: "spawn"},
		{id: "exit124", args: []string{"/bin/sh", "-c", "exit 124"}, failure: "exit", exit: 124},
		{id: "signal", args: []string{"/bin/sh", "-c", `kill -TERM "$$"`}, failure: "signal", signal: int(syscall.SIGTERM)},
		{id: "timeout", args: []string{"/bin/sh", "-c", `trap '' TERM; exec /bin/sleep 20`}, timeout: 125 * time.Millisecond, failure: "timeout", signal: int(syscall.SIGKILL)},
		{id: "dirty", args: []string{"/usr/bin/touch", "changed-by-command"}, failure: "postflight"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			request := nativeRequest(t, tc.id, repo, tc.args...)
			if tc.timeout > 0 {
				request.Timeout = tc.timeout
			}
			task, err := ExecuteCommand(t.Context(), r.ID, request)
			if err != nil {
				t.Fatal(err)
			}
			result := task.Command.Execution
			if task.State != "failed" || result.Cleanup != "confirmed" || result.Failure != tc.failure ||
				result.Signal != tc.signal || (tc.exit != 0 && (result.ExitCode == nil || *result.ExitCode != tc.exit)) {
				t.Fatalf("expected %s, got %+v (%s)", tc.failure, result, task.State)
			}
			if tc.failure == "postflight" && (result.After.Status != "dirty" || result.Before.Status != "clean") {
				t.Fatalf("Git observations = %+v", result)
			}
			if _, err := AcceptCommand(r.ID, tc.id, request.Revision); err == nil {
				t.Fatal("failure was accepted")
			}
		})
	}
	if err := os.Remove(filepath.Join(repo, "changed-by-command")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "implicit-shell-ran")); !os.IsNotExist(err) {
		t.Fatalf("implicit shell changed the tree: %v", err)
	}

	request := nativeRequest(t, "cancel", repo, "/bin/sleep", "20")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		task, err := ExecuteCommand(ctx, r.ID, request)
		if err == nil && (task.Command.Execution.Failure != "cancelled" || task.State != "failed" ||
			!commandGroupGone(task.Command.PID)) {
			t.Errorf("cancellation did not stop the group: %+v", task.Command)
		}
		finished <- err
	}()
	deadline := time.After(4 * time.Second)
	for {
		current, err := Load(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if task := current.Tasks[request.ID]; task != nil && task.State == "active" {
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("command returned before cancellation: %v", err)
		case <-deadline:
			t.Fatal("command did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}
