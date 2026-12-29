package runs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func reviewRequest(id, repo, target string) Reservation {
	return Reservation{
		ID: id, Tree: repo, Reviews: target, Brief: "Review the implementation.",
		Config: json.RawMessage(`{"sandbox":"read-only"}`),
	}
}

func mustReserve(t *testing.T, runID string, request Reservation) *Task {
	t.Helper()
	r, err := Reserve(runID, request)
	if err != nil {
		t.Fatal(err)
	}
	return r.Tasks[request.ID]
}

func TestReviewObjectiveAcrossReplacements(t *testing.T) {
	repo := testRepo(t)
	first := testRun(t, repo, 8)
	second, err := Create("next-run", repo, 8)
	if err != nil {
		t.Fatal(err)
	}
	original := mustReserve(t, first.ID, reviewRequest("original", repo, ""))
	if original.Objective != first.ID+"/original" {
		t.Fatalf("new objective = %q", original.Objective)
	}
	mustReserve(t, first.ID, reviewRequest("first-review", repo, original.ID))
	reportTask(t, first.ID, original.ID)

	sameRun := reviewRequest("same-run", repo, "")
	sameRun.Replaces = original.ID
	implementation := mustReserve(t, first.ID, sameRun)
	if implementation.Objective != original.Objective {
		t.Fatalf("same-run replacement objective = %q", implementation.Objective)
	}
	mustReserve(t, first.ID, reviewRequest("second-review", repo, implementation.ID))
	reportTask(t, first.ID, implementation.ID)

	crossRun := reviewRequest("cross-run", repo, "")
	crossRun.Replaces = first.ID + "/" + implementation.ID
	implementation = mustReserve(t, second.ID, crossRun)
	if implementation.Objective != original.Objective {
		t.Fatalf("cross-run replacement objective = %q", implementation.Objective)
	}
	mustReserve(t, second.ID, reviewRequest("third-review", repo, implementation.ID))
	if _, err := Reserve(second.ID, reviewRequest("fourth-review", repo, implementation.ID)); err == nil ||
		!strings.Contains(err.Error(), original.Objective+`" used 3 review rounds`) {
		t.Fatalf("cross-run budget = %v", err)
	}
	for _, runID := range []string{first.ID, second.ID} {
		snapshot, err := Load(runID)
		if err != nil {
			t.Fatal(err)
		}
		objectives, err := snapshot.Objectives()
		if err != nil || len(objectives) != 1 || objectives[0].RoundsUsed != 3 ||
			objectives[0].CurrentTask != second.ID+"/"+implementation.ID {
			t.Fatalf("objectives in %s = %+v, %v", runID, objectives, err)
		}
	}
}

func TestReviewReplacementAfterLostAttempt(t *testing.T) {
	for _, state := range []string{"failed", "retired"} {
		t.Run(state, func(t *testing.T) {
			repo := testRepo(t)
			r := testRun(t, repo, 6)
			mustReserve(t, r.ID, reviewRequest("implementation", repo, ""))
			mustReserve(t, r.ID, reviewRequest("lost", repo, "implementation"))
			if _, err := UpdateWithStateLock(r.ID, func(r *Run) error {
				return r.FollowUp(r.Tasks["lost"], "Second review request.", "")
			}); err != nil {
				t.Fatal(err)
			}
			updateRun(t, r.ID, func(r *Run) error {
				if state == "retired" {
					return r.Retire("lost", "Worker is gone")
				}
				r.Tasks["lost"].State = state
				return nil
			})
			mustReserve(t, r.ID, reviewRequest("other", repo, "implementation"))
			replacement := reviewRequest("replacement", repo, "")
			replacement.Replaces = "lost"
			if _, err := Reserve(r.ID, replacement); err == nil || !strings.Contains(err.Error(), "-reviews") {
				t.Fatalf("replacement reviewer without a target: %v", err)
			}
			replacement.Reviews = "implementation"
			task := mustReserve(t, r.ID, replacement)
			if task.Reviews != "implementation" || task.Replaces != r.ID+"/lost" || task.Objective != r.ID+"/implementation" {
				t.Fatalf("replacement reviewer = %+v", task)
			}
			if _, err := Reserve(r.ID, reviewRequest("extra", repo, "implementation")); err == nil ||
				!strings.Contains(err.Error(), "used 3 review rounds") {
				t.Fatalf("earlier attempt was not counted: %v", err)
			}
		})
	}
}

func TestParallelReviewerStarts(t *testing.T) {
	repo := testRepo(t)
	first := testRun(t, repo, 8)
	second, err := Create("second", repo, 8)
	if err != nil {
		t.Fatal(err)
	}
	mustReserve(t, first.ID, reviewRequest("implementation", repo, ""))
	reportTask(t, first.ID, "implementation")
	replacement := reviewRequest("implementation", repo, "")
	replacement.Replaces = first.ID + "/implementation"
	mustReserve(t, second.ID, replacement)
	for _, id := range []string{"one", "two"} {
		mustReserve(t, first.ID, reviewRequest(id, repo, "implementation"))
	}

	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	result := make(chan error, 2)
	for _, runID := range []string{first.ID, second.ID} {
		go func() {
			ready <- struct{}{}
			<-start
			_, err := Reserve(runID, reviewRequest("contender", repo, "implementation"))
			result <- err
		}()
	}
	<-ready
	<-ready
	close(start)
	succeeded := 0
	for range 2 {
		err := <-result
		if err == nil {
			succeeded++
		} else if !strings.Contains(err.Error(), "used 3 review rounds") {
			t.Errorf("parallel reservation: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("parallel reservations accepted = %d, want 1", succeeded)
	}
}

func TestReviewTargetValidation(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 8)
	mustReserve(t, r.ID, reviewRequest("implementation", repo, ""))
	mustReserve(t, r.ID, reviewRequest("reviewer", repo, "implementation"))
	mustReserve(t, r.ID, reviewRequest("unrelated", repo, ""))
	reportTask(t, r.ID, "unrelated")
	for _, tc := range []struct {
		target, replaces, want string
	}{
		{"new", "", "cannot review itself"},
		{"reviewer", "", "cannot review reviewer"},
		{"another/implementation", "", "unknown review target"},
		{"implementation", "unrelated", "different objectives"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			request := reviewRequest("new", repo, tc.target)
			request.Replaces = tc.replaces
			if _, err := Reserve(r.ID, request); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("invalid review target accepted or wrong error: %v", err)
			}
		})
	}
}

func TestLegacyLedgerObjective(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 4)
	task := mustReserve(t, r.ID, reviewRequest("legacy", repo, ""))
	path := filepath.Join(r.dir, ledgerName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := bytes.Replace(data, []byte(fmt.Sprintf("      \"objective\": %q,\n", task.Objective)), nil, 1)
	if bytes.Equal(data, old) {
		t.Fatal("fixture still contains the objective field")
	}
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	objectives, err := snapshot.Objectives()
	if err != nil || len(objectives) != 1 || objectives[0].Objective != r.ID+"/legacy" || objectives[0].RoundsUsed != 0 {
		t.Fatalf("legacy status = %+v, %v", objectives, err)
	}
	if trimmed := snapshot.Tasks[task.ID].Objective; trimmed != task.Objective {
		t.Fatalf("legacy objective = %q", trimmed)
	}
	reviewer := mustReserve(t, r.ID, reviewRequest("reviewer", repo, task.ID))
	if reviewer.Objective != task.Objective {
		t.Fatalf("review objective for legacy task = %q", reviewer.Objective)
	}
}

func TestObjectiveStatusAcrossReplacementAndDependencyChange(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 4)
	dependency := reserveTask(t, r.ID, "dependency", repo)
	reviewTask(t, r.ID, dependency.ID, dependency.Start)

	tree := filepath.Join(t.TempDir(), "implementation")
	testGit(t, repo, "worktree", "add", "-b", "implementation", tree)
	original := reserveTask(t, r.ID, "implementation", tree)
	reviewTask(t, r.ID, original.ID, original.Start)
	r, err := Reserve(r.ID, Reservation{
		ID: "replacement", Tree: tree, Replaces: original.ID, Deps: []string{dependency.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	checkCurrent := func(want bool) {
		t.Helper()
		objectives, err := r.Objectives()
		if err != nil || len(objectives) != 2 {
			t.Fatalf("status = %+v, %v", objectives, err)
		}
		status := objectives[1]
		if status.CurrentTask != r.ID+"/replacement" || status.AcceptedRevision != original.Start ||
			status.Current == nil || *status.Current != want {
			t.Fatalf("replacement objective = %+v, want current %v", status, want)
		}
	}
	checkCurrent(true)
	testGit(t, repo, "commit", "--allow-empty", "-m", "Change accepted dependency")
	checkCurrent(false)
}

func TestObjectiveStatusUsesAcceptingRunDependencies(t *testing.T) {
	repo := testRepo(t)
	first := testRun(t, repo, 4)
	dependency := reserveTask(t, first.ID, "dependency", repo)
	reviewTask(t, first.ID, dependency.ID, dependency.Start)
	tree := filepath.Join(t.TempDir(), "implementation")
	testGit(t, repo, "worktree", "add", "-b", "implementation", tree)
	original := reserveTask(t, first.ID, "implementation", tree, dependency.ID)
	reviewTask(t, first.ID, original.ID, original.Start)
	second := anotherRun(t, "second", repo, 4)
	replacement := mustReserve(t, second.ID, Reservation{
		ID: "replacement", Tree: tree, Replaces: first.ID + "/" + original.ID,
	})
	snapshot, err := Load(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool, probeError string) {
		t.Helper()
		objectives, err := snapshot.Objectives()
		if err != nil || len(objectives) != 1 {
			t.Fatalf("status = %+v, %v", objectives, err)
		}
		status := objectives[0]
		if status.CurrentTask != second.ID+"/"+replacement.ID || status.AcceptedRevision != original.Start {
			t.Fatalf("replacement objective = %+v", status)
		}
		if probeError != "" {
			if status.Current != nil || !strings.Contains(status.CurrentError, probeError) {
				t.Fatalf("replacement objective = %+v, want probe error %q", status, probeError)
			}
		} else if status.Current == nil || *status.Current != want || status.CurrentError != "" {
			t.Fatalf("replacement objective = %+v, want current %v", status, want)
		}
	}
	check(true, "")
	testGit(t, repo, "commit", "--allow-empty", "-m", "Change accepted dependency")
	check(false, "")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
if [ "$1" = symbolic-ref ]; then
    echo 'fixture dependency Git failure' >&2
    exit 42
fi
exec "$KORY_RUNS_TEST_GIT" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KORY_RUNS_TEST_GIT", realGit)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	check(false, "fixture dependency Git failure")
}

func TestObjectiveStatusAfterBranchSwitch(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 2)
	task := reserveTask(t, r.ID, "implementation", repo)
	reviewTask(t, r.ID, task.ID, task.Start)
	testGit(t, repo, "checkout", "-b", "other")
	for _, reconciled := range []bool{false, true} {
		if reconciled {
			reconcileRun(t, r.ID)
			testGit(t, repo, "checkout", task.Branch)
		}
		r, err := Load(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		objectives, err := r.Objectives()
		if err != nil || len(objectives) != 1 {
			t.Fatalf("status = %+v, %v", objectives, err)
		}
		if current := objectives[0].Current; current == nil || *current {
			t.Fatalf("reconciled %v: acceptance is current for a changed branch: %+v", reconciled, objectives[0])
		}
		if _, err := Reserve(r.ID, Reservation{ID: "dependent", Tree: repo, Deps: []string{task.ID}}); err == nil {
			t.Fatalf("reconciled %v: dependent work accepted", reconciled)
		}
	}
}

func TestObjectiveStatusAfterInheritedBranchSwitch(t *testing.T) {
	repo := testRepo(t)
	first := testRun(t, repo, 2)
	original := reserveTask(t, first.ID, "implementation", repo)
	reviewTask(t, first.ID, original.ID, original.Start)
	testGit(t, repo, "checkout", "-b", "other")
	second := anotherRun(t, "second", repo, 2)
	mustReserve(t, second.ID, Reservation{ID: "replacement", Tree: repo, Replaces: first.ID + "/" + original.ID})
	second, err := Load(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	objectives, err := second.Objectives()
	if err != nil || len(objectives) != 1 {
		t.Fatalf("status = %+v, %v", objectives, err)
	}
	if status := objectives[0]; status.CurrentTask != "second/replacement" || status.Current == nil || *status.Current {
		t.Fatalf("acceptance from another branch is current: %+v", status)
	}
}
