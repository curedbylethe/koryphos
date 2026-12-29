package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

func wrapReconcileGit(t *testing.T, script string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KORY_LOCK_TEST_GIT", git)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestSendRefusesDiscardedDependencyFailure(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief)
	mustInvoke(t, f.terminal, "worker", "review", "run", "task", "-revision", f.revision)
	tree := filepath.Join(t.TempDir(), "dependent")
	f.git(t, "worktree", "add", "-b", "dependent", tree)
	f.terminal.start = blockedTestWorker
	checkWorkerResult(t, f.terminal, 3, "dependent", "dialog",
		"worker", "start", "run", "dependent", "-brief", f.brief, "-after", "task", "-tree", tree)
	f.git(t, "commit", "--allow-empty", "-m", "New revision")

	dir := t.TempDir()
	entered, release := filepath.Join(dir, "entered"), filepath.Join(dir, "release")
	t.Setenv("KORY_LOCK_TEST_ENTERED", entered)
	t.Setenv("KORY_LOCK_TEST_RELEASE", release)
	wrapReconcileGit(t, `
if [ "$*" = "rev-parse --show-toplevel" ] && [ ! -e "$KORY_LOCK_TEST_ENTERED" ]; then
    touch "$KORY_LOCK_TEST_ENTERED"
    i=0
    while [ ! -e "$KORY_LOCK_TEST_RELEASE" ]; do
        [ "$i" -lt 250 ] || exit 1
        i=$((i + 1))
        sleep 0.02
    done
fi
exec "$KORY_LOCK_TEST_GIT" "$@"
`)

	f.terminal.inspect = sample{state: "idle", seq: "12"}.observe
	f.terminal.read = func(transport.Terminal) (string, error) { return "", nil }
	sends := 0
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		sends++
		return terminal, nil
	}
	var code int
	var stderr string
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, _, stderr = invoke(f.terminal, "worker", "send", "run", "dependent", "-brief", f.brief)
	}()
	defer func() {
		_ = os.WriteFile(release, nil, 0600)
		<-done
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("send did not enter the Git probe")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mustInvoke(t, f.terminal, "worker", "inspect", "run", "task")
	reviewed := mustTask(t, "task")
	record, err := recordedTerminal(reviewed)
	if err != nil || reviewed.State != "reviewed" || record.State != "idle" || record.Sequence != "12" {
		t.Fatalf("inspect did not update the reviewed task: %+v, %v", record, err)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	<-done
	if sends != 0 || code != 1 || !strings.Contains(stderr, "try worker send again") {
		t.Fatalf("send made %d transport sends, exit %d, stderr %q; want zero sends and a retryable error", sends, code, stderr)
	}
	record, err = recordedTerminal(mustTask(t, "dependent"))
	if err != nil || record.Dispatch != pending {
		t.Fatalf("dispatch = %q, %v; want pending", record.Dispatch, err)
	}
}

func TestResumeGitProbeAllowsReportAndAnswer(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "idle", seq: "13"}.observe
	f.git(t, "switch", "-c", "different")
	dir := t.TempDir()
	entered, release := filepath.Join(dir, "entered"), filepath.Join(dir, "release")
	t.Setenv("KORY_LOCK_TEST_ENTERED", entered)
	t.Setenv("KORY_LOCK_TEST_RELEASE", release)
	wrapReconcileGit(t, `
if [ "$*" = "rev-parse --show-toplevel" ]; then
    touch "$KORY_LOCK_TEST_ENTERED"
    while [ ! -e "$KORY_LOCK_TEST_RELEASE" ]; do sleep 0.02; done
fi
exec "$KORY_LOCK_TEST_GIT" "$@"
`)

	resumed := make(chan error, 1)
	go func() {
		_, err := (cli{terminal: f.terminal}).resume("run")
		resumed <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = os.WriteFile(release, nil, 0600)
			<-resumed
			t.Fatal("resume did not enter the Git probe")
		}
		time.Sleep(10 * time.Millisecond)
	}

	payload := codexPayload(t, "session", "one", "stored answer", "secret prompt")
	written := make(chan error, 1)
	go func() {
		code, out, stderr := invoke(terminalAPI{}, "turn", os.Getenv("XDG_STATE_HOME"), "run", "task", payload)
		if code != 0 {
			written <- fmt.Errorf("store answer: exit %d, %s%s", code, out, stderr)
			return
		}
		_, err := (cli{terminal: f.terminal}).report("run", "task", "explicit report", false)
		written <- err
	}()
	var writeErr error
	timedOut := false
	select {
	case writeErr = <-written:
	case <-time.After(5 * time.Second):
		timedOut = true
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	resumeErr := <-resumed
	if timedOut {
		writeErr = <-written
		t.Fatalf("answer and report could not finish during the Git probe: %v", writeErr)
	}
	if writeErr != nil || resumeErr != nil {
		t.Fatalf("report/answer: %v, resume: %v", writeErr, resumeErr)
	}
	task := mustTask(t, "task")
	if task.State != "reported" || task.Report != "explicit report" {
		t.Fatalf("resume overwrote the changed task: %+v", task)
	}
	if result := readResult(t); result.Text != "stored answer" {
		t.Fatalf("resume lost the answer: %+v", result)
	}
	// A later scan can refresh the changed task and must retain both writes.
	mustInvoke(t, f.terminal, "resume", "run")
	if task := mustTask(t, "task"); task.State != "stale" || task.StaleFrom != "reported" || task.Report != "explicit report" {
		t.Fatalf("resume did not apply fresh evidence: %+v", task)
	}
	if result := readResult(t); result.Text != "stored answer" {
		t.Fatalf("fresh scan lost the answer: %+v", result)
	}
}

func TestResumeLockTime36Worktrees(t *testing.T) {
	const taskCount = 36
	f := fixture(t, taskCount)
	trees := t.TempDir()
	for i := range taskCount {
		id := fmt.Sprintf("worker-%02d", i)
		tree := filepath.Join(trees, id)
		f.git(t, "worktree", "add", "-b", id, tree)
		if _, err := runs.Reserve("run", runs.Reservation{ID: id, Tree: tree, Brief: "test brief"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runs.Update("run", func(run *runs.Run) error {
		for _, task := range run.Tasks {
			task.State = "active"
			if err := storeTerminal(task, terminalRecord{
				Terminal: transport.Terminal{ID: task.ID, Status: "working", State: "working"},
				Dispatch: submitted,
				Turn:     running,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var firstObservation time.Time
	f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		if firstObservation.IsZero() {
			firstObservation = time.Now()
		}
		return echoTerminal(terminal, pending)
	}
	f.git(t, "-C", filepath.Join(trees, "worker-00"), "switch", "-c", "different")
	timing := t.TempDir()
	first, last := filepath.Join(timing, "first"), filepath.Join(timing, "last")
	t.Setenv("KORY_LOCK_TEST_FIRST", first)
	t.Setenv("KORY_LOCK_TEST_LAST", last)
	wrapReconcileGit(t, `
if [ ! -e "$KORY_LOCK_TEST_FIRST" ]; then touch "$KORY_LOCK_TEST_FIRST"; fi
status=0
"$KORY_LOCK_TEST_GIT" "$@" || status=$?
touch "$KORY_LOCK_TEST_LAST"
exit "$status"
`)

	start := time.Now()
	run, err := (cli{terminal: f.terminal}).resume("run")
	end := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	stale := run.Tasks["worker-00"]
	if stale.State != "stale" || run.Tasks["worker-35"].State != "active" {
		t.Fatal("resume did not publish the stale result and preserve the other observations")
	}
	if !run.UpdatedAt.Equal(stale.UpdatedAt) {
		t.Fatal("unchanged terminal observations rewrote the ledger")
	}
	firstProbe, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	lastProbe, err := os.Stat(last)
	if err != nil {
		t.Fatal(err)
	}
	// Reconcile batches all probes between its snapshot read and its ledger
	// update. Include both ends to bound all lock time, including observations.
	beforeProbes := firstProbe.ModTime().Sub(start)
	reconcileBound := beforeProbes + firstObservation.Sub(lastProbe.ModTime())
	resumeBound := beforeProbes + end.Sub(lastProbe.ModTime())
	t.Logf("%d worktrees: wall time %v, reconciliation lock upper bound %v, total resume lock upper bound %v",
		taskCount, end.Sub(start), reconcileBound, resumeBound)
}
