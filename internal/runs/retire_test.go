package runs

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRetireTransitions(t *testing.T) {
	repo := testRepo(t)
	for _, tc := range []struct {
		state  string
		accept bool
	}{
		{state: "reserved", accept: true},
		{state: "active", accept: true},
		{state: "uncertain", accept: true},
		{state: "blocked", accept: true},
		{state: "failed", accept: true},
		{state: "stale", accept: true},
		{state: "reported"},
		{state: "reviewed"},
		{state: "retired"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			r := testRun(t, repo, 1)
			reserveTask(t, r.ID, "worker", repo)
			updateRun(t, r.ID, func(r *Run) error {
				task := r.Tasks["worker"]
				task.State = tc.state
				task.Blocker = "previous reason"
				task.Terminal = json.RawMessage(`{"id":"previous-terminal"}`)
				if tc.state == "stale" {
					task.StaleFrom, task.StaleReason = "active", "branch changed"
				}
				return nil
			})
			before, err := Load(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Update(r.ID, func(r *Run) error { return r.Retire("worker", "worker exited") })
			if (err == nil) != tc.accept {
				t.Fatalf("retire from %s = %v, accepted should be %t", tc.state, err, tc.accept)
			}
			loaded, err := Load(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := *before.Tasks["worker"]
			got := loaded.Tasks["worker"]
			if tc.accept {
				want.State, want.Blocker = "retired", "worker exited"
				want.UpdatedAt = got.UpdatedAt
				if got.holdsSlot() {
					t.Fatal("retired task holds a slot")
				}
			}
			if !reflect.DeepEqual(got, &want) {
				t.Fatalf("task after retirement = %+v, want %+v", got, want)
			}
		})
	}
}

func TestRetireRejectsMissingTaskAndBlankReason(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 1)
	reserveTask(t, r.ID, "worker", repo)
	for _, tc := range []struct{ id, reason, message string }{
		{"missing", "worker exited", "unknown task"},
		{"worker", "", "reason"},
		{"worker", " \t\n", "reason"},
	} {
		_, err := Update(r.ID, func(r *Run) error { return r.Retire(tc.id, tc.reason) })
		if err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("retire %q with reason %q = %v, want %q", tc.id, tc.reason, err, tc.message)
		}
	}
}

func TestRetiredTaskReleasesSlotAndWorktree(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 1)
	other := anotherRun(t, "other", repo, 1)
	old := reserveTask(t, r.ID, "old", repo)
	updateRun(t, r.ID, func(r *Run) error {
		if err := r.Retire(old.ID, "worker stopped"); err != nil {
			return err
		}
		// Retirement does not promote any retained evidence to an accepted review.
		r.Tasks[old.ID].Reviewed = old.Start
		r.Tasks[old.ID].Report = "previous report"
		return nil
	})
	_, err := Reserve(r.ID, Reservation{ID: "dependent", Tree: repo, Deps: []string{old.ID}})
	if err == nil || !strings.Contains(err.Error(), "no accepted review") {
		t.Fatalf("dependency on retired task = %v", err)
	}
	_, err = Update(r.ID, func(r *Run) error { return r.Review(old.ID, old.Start) })
	if err == nil {
		t.Fatal("review accepted for a retired task")
	}
	next, err := Reserve(r.ID, Reservation{ID: "next", Tree: repo, Replaces: old.ID})
	if err != nil {
		t.Fatal(err)
	}
	updateRun(t, r.ID, func(r *Run) error { return r.Retire(next.Tasks["next"].ID, "worker stopped") })
	reserveTask(t, other.ID, "cross-run", repo)
}

func TestReconcileLeavesRetiredTaskAlone(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 1)
	task := reserveTask(t, r.ID, "worker", repo)
	before := updateRun(t, r.ID, func(r *Run) error {
		return r.Retire(task.ID, "worker exited")
	}).Tasks[task.ID]
	t.Setenv("PATH", t.TempDir())
	after := reconcileRun(t, r.ID).Tasks[task.ID]
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("reconcile changed a retired task: %+v", after)
	}
}
