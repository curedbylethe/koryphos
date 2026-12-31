package runs

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	output, err := git(dir, append([]string{"-c", "user.name=Runs Test", "-c", "user.email=runs@example.invalid",
		"-c", "commit.gpgSign=false", "-c", "core.hooksPath=" + filepath.Join(dir, ".no-hooks")}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func testRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	testGit(t, dir, "init", "--initial-branch=main")
	testGit(t, dir, "commit", "--allow-empty", "-m", "base")
	return dir
}

func testRun(t *testing.T, repo string, limit int) *Run {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "local", "state"))
	r, err := Create("release.1", repo, limit)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func updateRun(t *testing.T, id string, change func(*Run) error) *Run {
	t.Helper()
	r, err := Update(id, change)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func reserveTask(t *testing.T, run, task, tree string, deps ...string) *Task {
	t.Helper()
	r, err := Reserve(run, Reservation{
		ID: task, Tree: tree, Brief: "A private brief.\n", Deps: deps, Config: json.RawMessage(`{"mode":"custom"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return r.Tasks[task]
}

func reportTask(t *testing.T, run, task string) {
	t.Helper()
	updateRun(t, run, func(r *Run) error {
		r.Tasks[task].State = "reported"
		r.Tasks[task].Report = "Report contents"
		return nil
	})
}

func reviewTask(t *testing.T, run, task, revision string) {
	t.Helper()
	reportTask(t, run, task)
	updateRun(t, run, func(r *Run) error { return r.Review(task, revision) })
}

func TestReserveAndReview(t *testing.T) {
	repo := testRepo(t)
	tree := filepath.Join(t.TempDir(), "linked tree")
	testGit(t, repo, "worktree", "add", "-b", "worker/task", tree)
	r := testRun(t, repo, 2)
	if r.CreatedAt.IsZero() || r.UpdatedAt.IsZero() {
		t.Fatal("run timestamps are missing")
	}
	if _, err := Create(r.ID, tree, 2); err == nil {
		t.Fatal("duplicate run accepted")
	}
	task := reserveTask(t, r.ID, "writer", tree)
	head := testGit(t, tree, "rev-parse", "HEAD")
	if task.Branch != "worker/task" || task.Start != head || task.State != "reserved" ||
		task.Attempt != 1 || task.CreatedAt.IsZero() || task.UpdatedAt.IsZero() {
		t.Fatalf("reservation = %+v", task)
	}
	dir, err := Dir(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{
		filepath.Dir(dir): 0o700, dir: 0o700, task.Brief: 0o600,
		filepath.Join(dir, ledgerName): 0o600, filepath.Join(dir, "run.lock"): 0o600,
	} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("permissions at %s = %v, %v", path, info, err)
		}
	}
	brief, err := os.ReadFile(task.Brief)
	if err != nil || string(brief) != "A private brief.\n" {
		t.Fatalf("brief = %q, %v", brief, err)
	}
	for _, request := range []Reservation{
		{ID: "writer", Tree: tree},
		{ID: "bad/../task", Tree: tree},
		{ID: "child", Tree: tree, Deps: []string{"missing"}},
		{ID: "child", Tree: tree, Deps: []string{"writer"}},
		{ID: "child", Tree: tree, Config: json.RawMessage("{")},
	} {
		if _, err := Reserve(r.ID, request); err == nil {
			t.Fatal("accepted invalid reservation")
		}
	}
	for _, change := range []func(*Run) error{
		func(r *Run) error { return r.Review("writer", head) },
		func(r *Run) error {
			r.Tasks["writer"].State = "reported"
			r.Tasks["writer"].Report = " \n"
			return r.Review("writer", head)
		},
	} {
		if _, err := Update(r.ID, change); err == nil {
			t.Fatal("accepted invalid review")
		}
	}
	reportTask(t, r.ID, "writer")
	for _, revision := range []string{"", head[:12], "HEAD", strings.Repeat("0", len(head))} {
		if _, err := Update(r.ID, func(r *Run) error { return r.Review("writer", revision) }); err == nil {
			t.Fatalf("accepted review revision %q", revision)
		}
	}
	testGit(t, tree, "commit", "--allow-empty", "-m", "worker change")
	reviewed := testGit(t, tree, "rev-parse", "HEAD")
	r = updateRun(t, r.ID, func(r *Run) error {
		r.Tasks["writer"].Terminal = json.RawMessage(`{"id":"terminal"}`)
		return r.Review("writer", reviewed)
	})
	if r.Tasks["writer"].Reviewed != reviewed || r.Tasks["writer"].State != "reviewed" {
		t.Fatalf("review = %+v", r.Tasks["writer"])
	}
	if _, err := Reserve(r.ID, Reservation{ID: "child", Tree: tree, Deps: []string{"writer", "writer"}}); err == nil {
		t.Fatal("accepted duplicate dependency")
	}
	child := reserveTask(t, r.ID, "child", tree, "writer")
	if child.Tree != task.Tree || child.Brief == task.Brief {
		t.Fatalf("shared tree reservation = %+v", child)
	}
	r, err = Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(r.Tasks["writer"].Terminal) || !json.Valid(r.Tasks["writer"].Config) ||
		r.Tasks["writer"].Report != "Report contents" || r.Tasks["child"].Deps[0] != "writer" {
		t.Fatalf("round-trip lost task data: %+v", r.Tasks["writer"])
	}
}

func TestReconcileTransitiveStaleness(t *testing.T) {
	repo := testRepo(t)
	parent := filepath.Join(t.TempDir(), "parent")
	testGit(t, repo, "worktree", "add", "-b", "parent", parent)
	r := testRun(t, repo, 1)
	first := reserveTask(t, r.ID, "first", parent)
	reviewTask(t, r.ID, first.ID, first.Start)
	second := reserveTask(t, r.ID, "second", repo, first.ID)
	reviewTask(t, r.ID, second.ID, second.Start)
	third := reserveTask(t, r.ID, "third", repo, second.ID)
	updateRun(t, r.ID, func(r *Run) error {
		r.Tasks[third.ID].State = "active"
		r.Tasks[third.ID].Blocker = "retained context"
		r.Tasks[third.ID].Terminal = json.RawMessage(`"terminal-id"`)
		return nil
	})
	testGit(t, parent, "commit", "--allow-empty", "-m", "after review")
	// Dependent evidence must be verified even before manual reconciliation.
	updateRun(t, r.ID, func(r *Run) error {
		r.Limit++
		return nil
	})
	if _, err := Reserve(r.ID, Reservation{ID: "fourth", Tree: parent, Deps: []string{second.ID}}); err == nil {
		t.Fatal("accepted dependency with a stale ancestor")
	}
	r = reconcileRun(t, r.ID)
	for _, prior := range []*Task{first, second, third} {
		task := r.Tasks[prior.ID]
		if task.State != "stale" || task.StaleReason == "" || task.Attempt != 1 || task.Brief != prior.Brief {
			t.Fatalf("reconciled task = %+v", task)
		}
	}
	if task := r.Tasks[first.ID]; task.Reviewed != first.Start || task.Report != "Report contents" {
		t.Fatalf("review evidence lost: %+v", task)
	}
	if task := r.Tasks[third.ID]; task.StaleFrom != "active" || string(task.Terminal) != `"terminal-id"` ||
		task.Blocker != "retained context" {
		t.Fatalf("terminal evidence lost: %+v", task)
	}
	if _, err := Reserve(r.ID, Reservation{ID: "fourth", Tree: parent, Limit: 1}); err == nil || !strings.Contains(err.Error(), "concurrency limit of 1") {
		t.Fatalf("stale active terminal capacity check: %v", err)
	}
	r = reconcileRun(t, r.ID)
	if len(r.Tasks) != 3 || r.Tasks[third.ID].State != "stale" {
		t.Fatal("reconciliation retried or reset a task")
	}
}

func TestReconcileWithInconclusiveGitProbe(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 1)
	task := reserveTask(t, r.ID, "worker", repo)
	ledger := filepath.Join(r.dir, ledgerName)
	before, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, script string }{
		{name: "Git unavailable"},
		{name: "Git discovery failed", script: "#!/bin/sh\necho 'permission denied' >&2\nexit 128\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir()
			if tc.script != "" {
				if err := os.WriteFile(filepath.Join(path, "git"), []byte(tc.script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", path)
			if _, err := Reconcile(r.ID); err == nil {
				t.Error("reconciliation succeeded without checkout evidence")
			}
			after, err := os.ReadFile(ledger)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("failed reconciliation changed the ledger: %s, %v", after, err)
			}
		})
	}

	r = reconcileRun(t, r.ID)
	if task := r.Tasks[task.ID]; task.State != "reserved" || !task.holdsSlot() {
		t.Fatalf("reconciliation after restoring Git lost the reservation: %+v", task)
	}
	other := filepath.Join(t.TempDir(), "other")
	testGit(t, repo, "worktree", "add", "-b", "other", other)
	if _, err := Reserve(r.ID, Reservation{ID: "second", Tree: other}); err == nil || !strings.Contains(err.Error(), "concurrency limit") {
		t.Fatalf("expected the original reservation to occupy the slot, got %v", err)
	}
}

func TestCheckoutIdentityAndBranch(t *testing.T) {
	repo, other := testRepo(t), testRepo(t)
	// Give the independent repository the very same commit and branch name.
	testGit(t, other, "fetch", repo, "main")
	testGit(t, other, "reset", "--hard", "FETCH_HEAD")
	r := testRun(t, repo, 3)
	t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
	t.Setenv("GIT_WORK_TREE", repo)
	if _, err := Reserve(r.ID, Reservation{ID: "foreign", Tree: other}); err == nil {
		t.Fatal("accepted a different common Git directory")
	}
	linked := filepath.Join(t.TempDir(), "linked")
	testGit(t, repo, "worktree", "add", "-b", "linked", linked)
	missing := filepath.Join(t.TempDir(), "missing")
	testGit(t, repo, "worktree", "add", "-b", "missing", missing)
	wrongRepo := filepath.Join(t.TempDir(), "wrong-repo")
	testGit(t, repo, "worktree", "add", "-b", "wrong-repo", wrongRepo)
	first := reserveTask(t, r.ID, "branch", linked)
	second := reserveTask(t, r.ID, "missing", missing)
	third := reserveTask(t, r.ID, "different-repository", wrongRepo)
	testGit(t, linked, "switch", "-c", "changed")
	testGit(t, repo, "worktree", "remove", missing)
	testGit(t, repo, "worktree", "remove", wrongRepo)
	testGit(t, other, "worktree", "add", "-b", "wrong-repo", wrongRepo)
	reportTask(t, r.ID, first.ID)
	if _, err := Update(r.ID, func(r *Run) error { return r.Review(first.ID, first.Start) }); err == nil {
		t.Fatal("accepted a review after a branch change at the same HEAD")
	}
	r = reconcileRun(t, r.ID)
	for _, id := range []string{first.ID, second.ID, third.ID} {
		if r.Tasks[id].State != "stale" {
			t.Fatalf("invalid worktree not marked stale: %+v", r.Tasks[id])
		}
	}
	testGit(t, linked, "switch", "--detach")
	updateRun(t, r.ID, func(r *Run) error {
		r.Tasks[third.ID].State = "failed"
		return nil
	})
	if _, err := Reserve(r.ID, Reservation{ID: "detached", Tree: linked}); err == nil || !strings.Contains(err.Error(), "symbolic-ref") {
		t.Fatalf("expected detached HEAD rejection, got %v", err)
	}
}

func TestReconcileInvalidCheckout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, repo, tree string)
		reason string
	}{
		{
			name: "orphan branch",
			change: func(t *testing.T, _, tree string) {
				testGit(t, tree, "switch", "--orphan", "scratch")
			},
			reason: "worktree or branch changed",
		},
		{
			name: "unborn replacement repository",
			change: func(t *testing.T, repo, tree string) {
				testGit(t, repo, "worktree", "remove", tree)
				if err := os.Mkdir(tree, 0o700); err != nil {
					t.Fatal(err)
				}
				testGit(t, tree, "init", "--initial-branch=worker")
			},
			reason: "belongs to Git repository",
		},
		{
			name: "deleted branch ref",
			change: func(t *testing.T, _, tree string) {
				testGit(t, tree, "update-ref", "-d", "refs/heads/worker")
			},
			reason: "missing branch ref",
		},
		{
			name: "missing Git metadata",
			change: func(t *testing.T, repo, tree string) {
				if err := os.Rename(filepath.Join(tree, ".git"), tree+".git-pointer"); err != nil {
					t.Fatal(err)
				}
				if got := testGit(t, tree, "rev-parse", "--show-toplevel"); got != repo {
					t.Fatalf("Git fell through to %q, want enclosing repo %q", got, repo)
				}
				realGit, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				bin := t.TempDir()
				// The production Git helper strips inherited GIT_* variables.
				// Set the ceiling at the test subprocess boundary.
				wrapper := "#!/bin/sh\nGIT_CEILING_DIRECTORIES=\"$RUNS_TEST_GIT_CEILING\" exec \"$RUNS_TEST_GIT\" \"$@\"\n"
				if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("RUNS_TEST_GIT", realGit)
				t.Setenv("RUNS_TEST_GIT_CEILING", repo)
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			},
			reason: "invalid Git checkout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testRepo(t)
			tree := filepath.Join(t.TempDir(), "worker")
			if tc.name == "missing Git metadata" {
				var err error
				repo, err = canonicalDir(repo)
				if err != nil {
					t.Fatal(err)
				}
				tree = filepath.Join(repo, "worker")
			}
			testGit(t, repo, "worktree", "add", "-b", "worker", tree)
			r := testRun(t, repo, 2)
			worker := reserveTask(t, r.ID, "worker", tree)
			reviewTask(t, r.ID, worker.ID, worker.Start)
			child := reserveTask(t, r.ID, "child", repo, worker.ID)
			otherTree := filepath.Join(t.TempDir(), "other")
			testGit(t, repo, "worktree", "add", "-b", "other", otherTree)
			other := reserveTask(t, r.ID, "other", otherTree)

			tc.change(t, repo, tree)
			reconcileRun(t, r.ID)
			snapshot, err := Load(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if task := snapshot.Tasks[worker.ID]; task.State != "stale" ||
				task.StaleFrom != "reviewed" || !strings.Contains(task.StaleReason, tc.reason) ||
				task.Reviewed != worker.Start || task.Report != "Report contents" {
				t.Fatalf("invalid checkout did not retain stale review evidence: %+v", task)
			}
			if task := snapshot.Tasks[child.ID]; task.State != "stale" || !strings.Contains(task.StaleReason, tc.reason) {
				t.Fatalf("invalid checkout did not make its dependent stale: %+v", task)
			}
			if task := snapshot.Tasks[other.ID]; task.State != "reserved" {
				t.Fatalf("unrelated reservation changed: %+v", task)
			}
		})
	}
}

func TestReviewRejectsBranchSwitchDuringProbe(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 1)
	task := reserveTask(t, r.ID, "worker", repo)
	reportTask(t, r.ID, task.ID)
	testGit(t, repo, "switch", "-c", "other")
	testGit(t, repo, "commit", "--allow-empty", "-m", "other branch change")
	other := testGit(t, repo, "rev-parse", "HEAD")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = symbolic-ref ]; then
    ref=$("$KORY_RUNS_TEST_GIT" "$@") || exit "$?"
    if [ "$ref" = refs/heads/main ]; then
        "$KORY_RUNS_TEST_GIT" switch other >&2 || exit "$?"
    fi
    printf '%s\n' "$ref"
else
    exec "$KORY_RUNS_TEST_GIT" "$@"
fi
`
	if err := os.WriteFile(filepath.Join(wrapper, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, revision := range []struct{ name, hash string }{
		{"new branch revision", other},
		{"original branch revision", task.Start},
	} {
		testGit(t, repo, "switch", "main")
		t.Run(revision.name, func(t *testing.T) {
			t.Setenv("KORY_RUNS_TEST_GIT", realGit)
			t.Setenv("PATH", wrapper+string(os.PathListSeparator)+os.Getenv("PATH"))
			_, err := Update(r.ID, func(r *Run) error { return r.Review(task.ID, revision.hash) })
			if err == nil || !strings.Contains(err.Error(), "HEAD changed") {
				t.Errorf("expected review to reject the branch switch, got %v", err)
			}
		})
		if got := testGit(t, repo, "symbolic-ref", "--short", "HEAD"); got != "other" {
			t.Fatalf("fixture did not switch branches: HEAD points to %q", got)
		}
		snapshot, err := Load(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := snapshot.Tasks[task.ID]; got.State != "reported" || got.Reviewed != "" {
			t.Fatalf("branch switch published a review: %+v", got)
		}
	}
}

func TestInterruptedUpdateHelper(t *testing.T) {
	run := os.Getenv("KORY_RUNS_INTERRUPT_ID")
	if run == "" {
		return
	}
	_, err := update(run, func(r *Run) error {
		task := r.Tasks["stable"]
		task.State = "active"
		return r.FollowUp(task, "an unpublished brief", "")
	}, func(from, to string) error {
		if filepath.Dir(from) != filepath.Dir(to) || from == to || filepath.Base(to) != ledgerName {
			t.Fatalf("expected same-directory publication from a temporary file, got %q to %q", from, to)
		}
		draft, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		var pending Run
		if err := json.Unmarshal(draft, &pending); err != nil {
			t.Fatal(err)
		}
		if task := pending.Tasks["stable"]; task.Attempt != 2 || task.State != "active" {
			t.Fatal("publisher did not serialize the pending follow-up")
		}
		// Exit before rename without unwinding the update or releasing its flock explicitly.
		os.Exit(71)
		return nil
	})
	t.Fatalf("interrupted writer returned: %v", err)
}

func TestInterruptedUpdate(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 2)
	stable := reserveTask(t, r.ID, "stable", repo)
	cmd := exec.Command(os.Args[0], "-test.run=^TestInterruptedUpdateHelper$")
	cmd.Env = append(os.Environ(), "KORY_RUNS_INTERRUPT_ID="+r.ID)
	output, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 71 {
		t.Fatalf("writer did not reach interruption point: %v\n%s", err, output)
	}
	r, err = Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Tasks) != 1 || r.Tasks[stable.ID].State != "reserved" || r.Tasks[stable.ID].Brief != stable.Brief {
		t.Fatalf("interrupted writer changed the published ledger: %+v", r.Tasks)
	}
	brief, err := os.ReadFile(stable.Brief)
	if err != nil || string(brief) != "A private brief.\n" {
		t.Fatalf("published brief after interruption = %q, %v", brief, err)
	}
	recovered := updateRun(t, r.ID, func(r *Run) error {
		return r.FollowUp(r.Tasks[stable.ID], "a recovered brief", "")
	}).Tasks[stable.ID]
	brief, err = os.ReadFile(recovered.Brief)
	if err != nil || string(brief) != "a recovered brief" || recovered.Attempt != 2 {
		t.Fatalf("recovered brief = %q, %v, attempt %d", brief, err, recovered.Attempt)
	}
}
