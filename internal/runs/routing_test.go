package runs

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/profile"
)

func TestRouteOutcomeTransitions(t *testing.T) {
	now := time.Now()
	policy := profile.RoutePolicy{
		OnUnavailable: "fallback", OnStartupFailure: "retry", OnRateLimit: "fallback",
		OnDefect: "escalate", OnReviewEscalation: "escalate",
	}
	for _, tc := range []struct {
		evidence RouteEvidence
		outcome  RouteOutcome
		action   string
	}{
		{RouteEvidence{Outcome: HarnessUnavailable, Confirmed: true, Preflight: true}, HarnessUnavailable, "fallback"},
		{RouteEvidence{Outcome: AuthPermissionRequired, Confirmed: true}, AuthPermissionRequired, "stop"},
		{RouteEvidence{Outcome: RateLimitReached, Confirmed: true, Stopped: true, Reconciled: true, QuotaScopeVerified: true, AccountBinding: "same", CooldownUntil: now}, RateLimitReached, "fallback"},
		{RouteEvidence{Outcome: StartupFailure, Confirmed: true, Stopped: true, BeforeDelivery: true}, StartupFailure, "retry"},
		{RouteEvidence{Outcome: RateLimitReached, DeliveryUncertain: true}, UnconfirmedDelivery, "stop"},
		{RouteEvidence{Outcome: StartupFailure, Confirmed: true}, UncertainExecution, "stop"},
		{RouteEvidence{Outcome: VerificationFailure, Confirmed: true}, VerificationFailure, "stop"},
		{RouteEvidence{Outcome: ConfirmedDefect, Confirmed: true}, ConfirmedDefect, "stop"},
		{RouteEvidence{Outcome: ConfirmedDefect, Confirmed: true, ManagerConfirmed: true, Reference: "check:abc"}, ConfirmedDefect, "escalate"},
		{RouteEvidence{Outcome: AmbiguousRequirements, ManagerConfirmed: true}, AmbiguousRequirements, "stop"},
		{RouteEvidence{Outcome: ArchitecturalBlocker, ManagerConfirmed: true}, ArchitecturalBlocker, "stop"},
		{RouteEvidence{Outcome: RateLimitReached, Confirmed: true, Stopped: true, Reconciled: true, QuotaScopeVerified: true, CooldownUntil: now}, RateLimitReached, "stop"},
		{RouteEvidence{Outcome: RateLimitReached, Confirmed: true, Stopped: true, Reconciled: true, QuotaScopeVerified: true, AccountBinding: "same", CooldownUntil: now.Add(time.Minute)}, RateLimitReached, "stop"},
		{RouteEvidence{ReviewEscalation: true, ManagerConfirmed: true, Reference: "check:abc"}, "", "escalate"},
	} {
		if got := ClassifyRouteOutcome(tc.evidence); got != tc.outcome {
			t.Errorf("%+v classified as %s, want %s", tc.evidence, got, tc.outcome)
		}
		if got := RouteTransition(policy, false, 1, tc.evidence, now); got != tc.action {
			t.Errorf("%+v action = %s, want %s", tc.evidence, got, tc.action)
		}
		if got := RouteTransition(policy, false, 0, tc.evidence, now); got != "stop" {
			t.Errorf("exhausted %+v action = %s", tc.evidence, got)
		}
		if got := RouteTransition(policy, true, 1, tc.evidence, now); got == "fallback" || got == "retry" {
			t.Errorf("explicit profile substituted for %+v: %s", tc.evidence, got)
		}
	}
}

func TestRouteClaimUniqueAcrossRunsAndBudgetSurvivesReplacement(t *testing.T) {
	repo := testRepo(t)
	initial := testRun(t, repo, 3)
	first := anotherRun(t, "first", repo, 3)
	second := anotherRun(t, "second", repo, 3)
	order := []string{"reader", "replacement"}
	record := RouteRecord{
		Version: RouteVersion, ID: initial.ID + "/task", Category: "implementation", Phase: "initial",
		Policy:         profile.RoutePolicy{Profiles: order, MaxAttempts: 2, OnStartupFailure: "fallback"},
		CandidateOrder: order, SelectedProfile: order[0], AttemptBudget: 2,
		Settings:       profile.Settings{Harness: "codex", Sandbox: "read-only", Mode: "interactive", Account: "team"},
		AccountBinding: "same",
	}
	reserved, err := Reserve(initial.ID, Reservation{ID: "task", Tree: repo, Config: []byte(codexReader), Brief: "first",
		Route: &RouteAdmission{Record: record}})
	if err != nil || reserved.Tasks["task"].Route.LaunchClaimID != record.ID {
		t.Fatalf("initial claim = %+v, %v", reserved, err)
	}
	if _, err := Reserve(first.ID, Reservation{ID: "child", Tree: repo, Replaces: record.ID,
		Route: &RouteAdmission{Record: record, Previous: reserved.Tasks["task"]}}); err == nil {
		t.Fatal("replacement admitted while a claimed launch had no confirmed exit")
	}
	evidence := RouteEvidence{Outcome: StartupFailure, Confirmed: true, BeforeDelivery: true, Stopped: true}
	current := updateRun(t, initial.ID, func(r *Run) error {
		task := r.Tasks["task"]
		task.State = "failed"
		r.AddRouteOutcome(task, evidence, "fallback", "startup_failure")
		return nil
	}).Tasks["task"]
	record.CandidateIndex, record.SelectedProfile = 1, order[1]
	testGit(t, repo, "switch", "-c", "moved-branch")
	if _, err := Reserve(first.ID, Reservation{ID: "child", Tree: repo, Config: []byte(codexReader), Replaces: record.ID, Brief: "next",
		Route: &RouteAdmission{Record: record, Previous: current, Action: "fallback", Evidence: evidence}}); err == nil ||
		!strings.Contains(err.Error(), "recorded checkout") {
		t.Fatalf("fallback on a different branch at the same revision = %v", err)
	}
	testGit(t, repo, "switch", "main")

	type result struct {
		run *Run
		err error
	}
	results := make(chan result, 2)
	var group sync.WaitGroup
	for _, target := range []*Run{first, second} {
		group.Add(1)
		go func() {
			defer group.Done()
			run, err := Reserve(target.ID, Reservation{ID: "child", Tree: repo, Config: []byte(codexReader), Replaces: record.ID, Brief: "next",
				Route: &RouteAdmission{Record: record, Previous: current, Action: "fallback", Evidence: evidence}})
			results <- result{run, err}
		}()
	}
	group.Wait()
	close(results)
	var winner *Run
	refusals := 0
	for result := range results {
		switch {
		case result.err == nil:
			if winner != nil {
				t.Fatal("two runs reserved a successor")
			}
			winner = result.run
		case strings.Contains(result.err.Error(), "already has successor"):
			refusals++
		default:
			t.Fatal(result.err)
		}
	}
	if winner == nil || refusals != 1 {
		t.Fatalf("winner = %v, refusals = %d", winner, refusals)
	}
	child := winner.Tasks["child"]
	if child.Route.AttemptsUsed != 2 || child.Route.Predecessor != record.ID ||
		child.Route.LaunchClaimID != winner.ID+"/child" || child.Handoff.Route.Previous != record.ID ||
		child.Objective != current.Objective || child.roundsUsed() != 0 {
		t.Fatalf("replacement claim = %+v, handoff = %+v", child.Route, child.Handoff)
	}
	child = updateRun(t, winner.ID, func(r *Run) error {
		r.Tasks["child"].State = "failed"
		return nil
	}).Tasks["child"]
	_, err = Reserve(initial.ID, Reservation{ID: "third", Tree: repo, Replaces: fmt.Sprintf("%s/child", winner.ID),
		Route: &RouteAdmission{Record: record, Previous: child}})
	if err == nil || !strings.Contains(err.Error(), "budget exhausted") {
		t.Fatalf("route cap across runs = %v", err)
	}
}

func TestLegacyRunHasNoRouteHistory(t *testing.T) {
	repo := testRepo(t)
	run := testRun(t, repo, 3)
	reserveTask(t, run.ID, "legacy", repo)
	saved, err := Load(run.ID)
	if err != nil || saved.Tasks["legacy"].Route != nil || len(saved.RouteDecisions) != 0 {
		t.Fatalf("legacy load = %+v, %v", saved, err)
	}
}

func TestRouteBudgetCannotAuthorizeFourthReviewRound(t *testing.T) {
	repo := testRepo(t)
	run := testRun(t, repo, 8)
	mustReserve(t, run.ID, reviewRequest("implementation", repo, ""))
	for _, id := range []string{"first", "second", "third"} {
		mustReserve(t, run.ID, reviewRequest(id, repo, "implementation"))
	}
	request := reviewRequest("fourth", repo, "implementation")
	request.Route = &RouteAdmission{Record: RouteRecord{
		Version: RouteVersion, ID: run.ID + "/fourth", Category: "review", Phase: "initial",
		SelectedProfile: "reviewer", CandidateOrder: []string{"reviewer"}, AttemptBudget: 5,
	}}
	if _, err := Reserve(run.ID, request); err == nil || !strings.Contains(err.Error(), "used 3 review rounds") {
		t.Fatalf("routed review bypassed review-round cap: %v", err)
	}
	request.OverBudget = "Manager authorized an extra review round"
	task := mustReserve(t, run.ID, request)
	if task.Route.AttemptsUsed != 1 || task.Route.AttemptBudget != 5 || len(task.ExtraRounds) != 1 ||
		task.ExtraRounds[0].Round != 4 {
		t.Fatalf("attempt and review budgets = %+v, %+v", task.Route, task.ExtraRounds)
	}
}
