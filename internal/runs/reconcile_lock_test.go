package runs

import (
	"path/filepath"
	"testing"
)

func reconcileRun(t *testing.T, id string) *Run {
	t.Helper()
	reconciled, err := Reconcile(id)
	if err != nil {
		t.Fatal(err)
	}
	return reconciled
}

func TestReconcileDiscardsChangedDependencyEvidence(t *testing.T) {
	repo := testRepo(t)
	run := testRun(t, repo, 4)
	root := reserveTask(t, run.ID, "root", repo)
	reviewTask(t, run.ID, root.ID, root.Start)

	tree := func(id string) string {
		dir := filepath.Join(t.TempDir(), id)
		testGit(t, repo, "worktree", "add", "-b", id, dir)
		return dir
	}
	middle := reserveTask(t, run.ID, "middle", tree("middle"), root.ID)
	reviewTask(t, run.ID, middle.ID, middle.Start)
	leaf := reserveTask(t, run.ID, "leaf", tree("leaf"), middle.ID)
	independent := reserveTask(t, run.ID, "independent", tree("independent"))

	testGit(t, repo, "commit", "--allow-empty", "-m", "New revision")
	testGit(t, independent.Tree, "switch", "-c", "different")
	snapshot, err := Load(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	probe := probeReconciliation(snapshot)
	for _, task := range []*Task{root, middle, leaf, independent} {
		if probe.failures[task.ID] == nil {
			t.Fatalf("expected old evidence to mark %s stale", task.ID)
		}
	}

	head := testGit(t, repo, "rev-parse", "HEAD")
	reviewTask(t, run.ID, root.ID, head)
	after := updateRun(t, run.ID, probe.apply)
	for _, task := range []*Task{root, middle, leaf} {
		if got := after.Tasks[task.ID]; got.State == "stale" {
			t.Errorf("discarded evidence marked %s stale: %s", got.ID, got.StaleReason)
		}
	}
	if after.Tasks[root.ID].Reviewed != head || after.Tasks[independent.ID].State != "stale" {
		t.Fatalf("lost current review or independent stale result: root=%+v independent=%+v",
			after.Tasks[root.ID], after.Tasks[independent.ID])
	}
}
