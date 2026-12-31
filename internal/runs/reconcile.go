package runs

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
)

// Reconcile checks Git against a snapshot, then marks tasks stale using only
// evidence whose task and dependencies still match the ledger.
func Reconcile(runID string) (*Run, error) {
	return reconcile(runID, "")
}

// ReconcileForDispatch refuses submission when a failed Git check for the
// target was discarded because the task or one of its dependencies changed.
func ReconcileForDispatch(runID, taskID string) error {
	_, err := reconcile(runID, taskID)
	return err
}

func reconcile(runID, dispatchTask string) (*Run, error) {
	snapshot, err := Load(runID)
	if err != nil {
		return nil, err
	}
	probe := probeReconciliation(snapshot)
	checks := probeAcceptanceChecks(probe.evidence)
	observeLaunches := snapshot.Attribution != nil && len(snapshot.Attribution.ReviewerLaunches) != 0
	if len(probe.failures) == 0 && len(checks) == 0 && !observeLaunches {
		return Load(runID)
	}
	var probeErr error
	run, err := Update(runID, func(current *Run) error {
		var changed bool
		changed, probeErr = probe.applyFailures(current)
		changed = applyAcceptanceChecks(current, checks) || changed
		if observeLaunches {
			for _, task := range current.Tasks {
				changed = current.ObserveReviewerLaunch(task, false) || changed
			}
		}
		if probeErr != nil && !changed {
			return probeErr
		}
		if !changed {
			return ErrUnchanged
		}
		return nil
	})
	if err == nil && probeErr != nil {
		return nil, probeErr
	}
	if err == nil && probe.failures[dispatchTask] != nil {
		// An applied failure already prevents submission through the stale state.
		if task := run.Tasks[dispatchTask]; task == nil || task.State != "stale" {
			return nil, fmt.Errorf("Git verification for task %q became outdated during a run update; try worker send again", dispatchTask)
		}
	}
	return run, err
}

type gitReconciliation struct {
	snapshot *Run
	failures map[string]error
	evidence *gitEvidence
}

func probeReconciliation(snapshot *Run) *gitReconciliation {
	evidence := newEvidence(snapshot)
	failures := make(map[string]error)
	for id, task := range snapshot.Tasks {
		if task.State == "stale" || task.State == "retired" || (task.Command != nil && task.State != "reviewed") {
			continue
		}
		var err error
		if task.State == "reviewed" {
			err = evidence.reviewed(id)
		} else {
			_, err = evidence.taskCheckout(task)
			if err == nil {
				err = evidence.dependencies(task)
			}
		}
		if err != nil {
			failures[id] = err
		}
	}
	return &gitReconciliation{snapshot: snapshot, failures: failures, evidence: evidence}
}

func (probe *gitReconciliation) apply(current *Run) error {
	_, err := probe.applyFailures(current)
	return err
}

func (probe *gitReconciliation) applyFailures(current *Run) (bool, error) {
	if len(probe.failures) == 0 || current.Repo != probe.snapshot.Repo ||
		!current.CreatedAt.Equal(probe.snapshot.CreatedAt) {
		return false, nil
	}

	// A changed dependency invalidates observations about its dependents too,
	// including when a previously missing dependency has been added.
	dependents := make(map[string][]string)
	for id, task := range probe.snapshot.Tasks {
		for _, dep := range task.Deps {
			dependents[dep] = append(dependents[dep], id)
		}
	}
	changed := make(map[string]bool)
	var queue []string
	for id, task := range current.Tasks {
		if !reflect.DeepEqual(task, probe.snapshot.Tasks[id]) {
			queue = append(queue, id)
		}
	}
	for id := range probe.snapshot.Tasks {
		if current.Tasks[id] == nil {
			queue = append(queue, id)
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if !changed[id] {
			changed[id] = true
			queue = append(queue, dependents[id]...)
		}
	}

	for id, err := range probe.failures {
		if !changed[id] && errors.Is(err, errCheckoutProbe) && probe.snapshot.latestAcceptance(id).ID == "" {
			return false, fmt.Errorf("reconcile task %q: %w", id, err)
		}
	}
	applied := false
	for id, err := range probe.failures {
		if !changed[id] && !errors.Is(err, errCheckoutProbe) {
			task := current.Tasks[id]
			task.StaleFrom = task.State
			task.State = "stale"
			task.StaleReason = err.Error()
			applied = true
		}
	}
	return applied, nil
}

func (r *Run) latestAcceptance(task string) CanonicalAcceptance {
	if r.Attribution != nil {
		for _, accepted := range slices.Backward(r.Attribution.Acceptances) {
			if accepted.TaskID == task {
				return accepted
			}
		}
	}
	return CanonicalAcceptance{}
}

type acceptanceProbe struct {
	task  *Task
	check PostAcceptanceCheck
}

func probeAcceptanceChecks(evidence *gitEvidence) []acceptanceProbe {
	r := evidence.run
	if r.Attribution == nil || len(r.Attribution.Acceptances) == 0 {
		return nil
	}
	var checks []acceptanceProbe
	for _, id := range slices.Sorted(maps.Keys(r.Tasks)) {
		task := r.Tasks[id]
		accepted := r.latestAcceptance(id)
		if accepted.ID == "" {
			continue
		}
		check := PostAcceptanceCheck{
			AcceptanceID: accepted.ID, TaskID: id, AcceptedRevision: accepted.Revision,
			Source: "reconcile", State: "unknown",
		}
		actual, err := evidence.taskCheckout(task)
		if err != nil {
			check.Detail = "checkout unavailable"
		} else {
			check.ObservedRevision = actual.head
			dirty, count, err := worktreeDirty(actual.root)
			check.DirtyPathsCount = count
			switch {
			case err != nil:
				check.Detail = "working tree status unavailable"
			case actual.head != accepted.Revision:
				check.State = "changed_head"
			case dirty:
				check.State = "dirty_tree"
			default:
				check.State = "clean"
			}
		}
		checks = append(checks, acceptanceProbe{task, check})
	}
	return checks
}

func applyAcceptanceChecks(r *Run, checks []acceptanceProbe) bool {
	changed := false
	for _, probe := range checks {
		task, check := r.Tasks[probe.check.TaskID], probe.check
		if task == nil || task.Tree != probe.task.Tree || task.Branch != probe.task.Branch ||
			task.TreeIdentity != probe.task.TreeIdentity || r.latestAcceptance(task.ID).ID != check.AcceptanceID {
			continue
		}
		var last PostAcceptanceCheck
		for _, previous := range slices.Backward(r.Attribution.PostAcceptanceChecks) {
			if previous.AcceptanceID == check.AcceptanceID {
				last = previous
				break
			}
		}
		last.AttributionEvent = AttributionEvent{}
		if last == check {
			continue
		}
		check.AttributionEvent = r.attributionEvent("post-acceptance-check", task.Objective)
		r.Attribution.PostAcceptanceChecks = append(r.Attribution.PostAcceptanceChecks, check)
		changed = true
	}
	return changed
}
