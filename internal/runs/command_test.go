package runs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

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
