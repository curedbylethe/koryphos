package runs

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const reviewBudget = 3

// ExtraRound records the reason supplied when the objective used its budget.
type ExtraRound struct {
	Round  int    `json:"round"`
	Reason string `json:"reason"`
}

func (r *Run) taskObjective(id, reviews, replaces, objective string) (string, error) {
	if replaces == "" {
		objective = r.ID + "/" + id
	}
	if reviews == "" {
		return objective, nil
	}
	target := r.Tasks[reviews]
	switch {
	case reviews == id:
		return "", fmt.Errorf("task %q cannot review itself", id)
	case target == nil:
		return "", fmt.Errorf("unknown review target %q in run %q", reviews, r.ID)
	case target.Command != nil:
		return "", fmt.Errorf("use command accept for task %q", reviews)
	case target.Reviews != "":
		return "", fmt.Errorf("task %q cannot review reviewer %q", id, reviews)
	case replaces != "" && objective != target.Objective:
		return "", fmt.Errorf("replacement %q and review target %q serve different objectives", replaces, reviews)
	}
	return target.Objective, nil
}

func (task *Task) roundsUsed() int {
	if task.Reviews == "" {
		return 0
	}
	state := task.State
	if state == "stale" {
		state = task.StaleFrom
	}
	used := task.Attempt
	if (state == "failed" || state == "retired") && strings.TrimSpace(task.Report) == "" {
		used--
	}
	return used
}

func (r *Run) reserveReviewRound(task *Task, reason, scope, candidate string) error {
	reason = strings.TrimSpace(reason)
	if task.Reviews == "" {
		if reason != "" {
			return errors.New("-over-budget requires a reviewer")
		}
		return nil
	}
	used := 0
	if err := r.eachRun(func(run *Run) {
		for _, existing := range run.Tasks {
			if existing.Objective == task.Objective {
				used += existing.roundsUsed()
			}
		}
	}); err != nil {
		return err
	}
	if used < reviewBudget {
		return nil
	}
	if reason == "" {
		return fmt.Errorf("objective %q used %d review rounds. Decide on the findings, simplify, narrow the scope, record follow-ups, escalate, or give a reason with -over-budget", task.Objective, used)
	}
	task.ExtraRounds = append(task.ExtraRounds, ExtraRound{Round: used + 1, Reason: reason})
	r.recordException(task, candidate, "review_budget_over_limit", reason, scope, "")
	return nil
}

// ObjectiveStatus summarizes an objective represented in the requested run.
type ObjectiveStatus struct {
	Attribution      *AttributionSummary `json:"attribution,omitempty"`
	Objective        string              `json:"objective"`
	CurrentTask      string              `json:"current_task"`
	RoundsUsed       int                 `json:"rounds_used"`
	Budget           int                 `json:"budget"`
	ExtraRounds      []ExtraRound        `json:"extra_rounds"`
	AcceptedRevision string              `json:"accepted_revision"`
	Current          *bool               `json:"current,omitempty"`
	CurrentError     string              `json:"current_error,omitempty"`
}

type taskLocation struct {
	run  *Run
	task *Task
}

func (loc taskLocation) ref() string {
	return loc.run.ID + "/" + loc.task.ID
}

func (loc taskLocation) newerThan(other taskLocation) bool {
	if other.task == nil {
		return true
	}
	if byTime := loc.task.CreatedAt.Compare(other.task.CreatedAt); byTime != 0 {
		return byTime > 0
	}
	return loc.ref() > other.ref()
}

// Objectives reads objective history and checks the current checkout without
// reconciling or publishing any run.
func (r *Run) Objectives() ([]ObjectiveStatus, error) {
	type history struct {
		status            ObjectiveStatus
		current, accepted taskLocation
	}
	histories := make(map[string]*history)
	for _, task := range r.Tasks {
		if task.Command != nil {
			continue
		}
		histories[task.Objective] = &history{status: ObjectiveStatus{
			Objective: task.Objective, Budget: reviewBudget, ExtraRounds: []ExtraRound{},
		}}
	}
	if len(histories) != 0 {
		if err := r.eachRun(func(run *Run) {
			for _, task := range run.Tasks {
				h := histories[task.Objective]
				if h == nil {
					continue
				}
				h.status.RoundsUsed += task.roundsUsed()
				h.status.ExtraRounds = append(h.status.ExtraRounds, task.ExtraRounds...)
				if task.Reviews != "" {
					continue
				}
				loc := taskLocation{run, task}
				if loc.newerThan(h.current) {
					h.current = loc
				}
				if task.Reviewed != "" && loc.newerThan(h.accepted) {
					h.accepted = loc
				}
			}
		}); err != nil {
			return nil, err
		}
	}
	attribution := make(map[string]*objectiveAttribution, len(histories))
	for objective := range histories {
		attribution[objective] = &objectiveAttribution{}
	}
	if len(attribution) != 0 {
		if err := r.attributionHistory(attribution); err != nil {
			return nil, err
		}
	}
	statuses := make([]ObjectiveStatus, 0, len(histories))
	for _, h := range histories {
		status := h.status
		status.Attribution = objectiveAttributionSummary(attribution[status.Objective])
		if h.current.task != nil {
			status.CurrentTask = h.current.ref()
		}
		if h.accepted.task != nil {
			status.AcceptedRevision = h.accepted.task.Reviewed
			status.Current, status.CurrentError = h.current.checkCurrent(h.accepted)
		}
		slices.SortFunc(status.ExtraRounds, func(a, b ExtraRound) int {
			return cmp.Or(cmp.Compare(a.Round, b.Round), strings.Compare(a.Reason, b.Reason))
		})
		statuses = append(statuses, status)
	}
	slices.SortFunc(statuses, func(a, b ObjectiveStatus) int { return strings.Compare(a.Objective, b.Objective) })
	return statuses, nil
}

func (loc taskLocation) checkCurrent(accepted taskLocation) (*bool, string) {
	evidence := newEvidence(loc.run)
	actual, err := evidence.taskCheckout(loc.task)
	if errors.Is(err, errCheckoutProbe) {
		return nil, err.Error()
	}
	current := err == nil && actual.head == accepted.task.Reviewed
	if !current {
		return &current, ""
	}
	err = evidence.dependencies(loc.task)
	if err == nil {
		// The acceptance must also hold for dependent work in its own run.
		err = newEvidence(accepted.run).reviewed(accepted.task.ID)
	}
	if errors.Is(err, errCheckoutProbe) {
		return nil, err.Error()
	}
	current = err == nil
	return &current, ""
}
