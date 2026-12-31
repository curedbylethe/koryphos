package runs

import (
	"errors"
	"fmt"
	"reflect"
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
	if len(probe.failures) == 0 {
		return Load(runID)
	}
	run, err := Update(runID, probe.apply)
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
	return &gitReconciliation{snapshot: snapshot, failures: failures}
}

func (probe *gitReconciliation) apply(current *Run) error {
	if len(probe.failures) == 0 || current.Repo != probe.snapshot.Repo ||
		!current.CreatedAt.Equal(probe.snapshot.CreatedAt) {
		return nil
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
		if !changed[id] && errors.Is(err, errCheckoutProbe) {
			return fmt.Errorf("reconcile task %q: %w", id, err)
		}
	}
	for id, err := range probe.failures {
		if !changed[id] {
			task := current.Tasks[id]
			task.StaleFrom = task.State
			task.State = "stale"
			task.StaleReason = err.Error()
		}
	}
	return nil
}
