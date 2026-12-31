package runs

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func attributionWorktree(t *testing.T, repo, branch string) string {
	t.Helper()
	tree := filepath.Join(t.TempDir(), branch)
	testGit(t, repo, "worktree", "add", "-b", branch, tree)
	return tree
}

func publishAttributionCandidate(t *testing.T, run, task string) *Run {
	t.Helper()
	return updateRun(t, run, func(r *Run) error {
		target := r.Tasks[task]
		target.State, target.Report = "reported", "private report prose"
		return r.PublishCandidate(target, target.Start)
	})
}

func recordAttributionDisposition(t *testing.T, run, task, decision, scope string, findings ...string) *Run {
	t.Helper()
	return updateRun(t, run, func(r *Run) error {
		return r.RecordDisposition(task, DispositionRequest{
			Revision: r.Tasks[task].Start, Decision: decision, Scope: scope,
			FindingIDs: findings, Rule: "private waiver rule", Reason: "private disposition reason",
		})
	})
}

func TestAttributionFirstPassAcrossRuns(t *testing.T) {
	repo := testRepo(t)
	origin := testRun(t, repo, 8)
	successor, err := Create("successor", repo, 8)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pass", "changes", "missing", "waiver", "legacy", "nonreview"} {
		tree := attributionWorktree(t, repo, id)
		if _, err := Reserve(origin.ID, Reservation{
			ID: id, Tree: tree, NonReview: id == "nonreview",
			Producer: AttemptProducer{Profile: "writer", Harness: "codex", Category: "implementation", RouteSource: "category_mapping"},
		}); err != nil {
			t.Fatal(err)
		}
		if id != "legacy" && id != "nonreview" && id != "missing" {
			publishAttributionCandidate(t, origin.ID, id)
		}
	}
	origin = updateRun(t, origin.ID, func(r *Run) error {
		task := r.Tasks["legacy"]
		task.State, task.Report = "reviewed", "private legacy report"
		task.Reviewed = task.Start
		return nil
	})
	// A confirmed startup failure and infrastructure replacement preserve the
	// identity and producer of the first reviewable candidate.
	if _, err := Reserve(origin.ID, Reservation{
		ID: "failed-review", Tree: attributionWorktree(t, repo, "failed-review"), Reviews: "pass",
		Attribution: AttemptAttribution{Scope: "full"},
		Producer:    AttemptProducer{Profile: "first-reader", Harness: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	origin = updateRun(t, origin.ID, func(r *Run) error {
		reviewer := r.Tasks["failed-review"]
		reviewer.State = "failed"
		r.ObserveReviewerLaunch(reviewer, true)
		return nil
	})
	if _, err := Reserve(successor.ID, Reservation{
		ID: "retry", Tree: attributionWorktree(t, repo, "retry"), Replaces: origin.ID + "/pass",
		Producer:    AttemptProducer{Profile: "replacement-writer", Harness: "codex"},
		Attribution: AttemptAttribution{Cause: "infra_retry", Because: "missing-terminal"},
	}); err != nil {
		t.Fatal(err)
	}
	successor = publishAttributionCandidate(t, successor.ID, "retry")
	inherited := successor.Attribution.Candidates[successor.Tasks["retry"].CandidateID]
	if inherited.ID != origin.Tasks["pass"].CandidateID || inherited.Profile != "writer" || inherited.InheritedFrom != origin.ID+"/pass" {
		t.Fatalf("replacement candidate = %+v", inherited)
	}
	recordAttributionDisposition(t, successor.ID, "retry", "accept", "full")

	recordAttributionDisposition(t, origin.ID, "changes", "changes_requested", "full", "finding-1", "finding-1")
	if _, err := Reserve(successor.ID, Reservation{
		ID: "repair", Tree: attributionWorktree(t, repo, "repair"), Replaces: origin.ID + "/changes",
		Producer:    AttemptProducer{Profile: "repair-writer", Harness: "claude"},
		Attribution: AttemptAttribution{Cause: "remediation", Because: "finding-1"},
	}); err != nil {
		t.Fatal(err)
	}
	repair := publishAttributionCandidate(t, successor.ID, "repair")
	if repair.Tasks["repair"].CandidateID != origin.Tasks["changes"].CandidateID {
		t.Fatal("unchanged repair lost candidate identity")
	}
	recordAttributionDisposition(t, successor.ID, "repair", "changes_requested", "targeted", "finding-1")
	// A newly published candidate can receive an independent targeted acceptance.
	tree := repair.Tasks["repair"].Tree
	testGit(t, tree, "commit", "--allow-empty", "-m", "repair")
	updateRun(t, successor.ID, func(r *Run) error {
		return r.PublishCandidate(r.Tasks["repair"], testGit(t, tree, "rev-parse", "HEAD"))
	})
	successor = updateRun(t, successor.ID, func(r *Run) error {
		return r.RecordDisposition("repair", DispositionRequest{
			Revision: r.Tasks["repair"].ReportedRevision, Decision: "accept", Scope: "targeted",
		})
	})
	if len(successor.Attribution.Defects) != 0 {
		t.Fatalf("successor duplicated a finding: %+v", successor.Attribution.Defects)
	}
	origin = recordAttributionDisposition(t, origin.ID, "waiver", "exception", "full")
	ledger := filepath.Join(origin.dir, ledgerName)
	before, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	got := origin.Analytics()
	if a := got.FirstPass; a.Status != "measured" || a.Numerator != 1 || a.Denominator != 2 ||
		a.Unknown != 3 || a.Excluded != 1 || a.Rate == nil || *a.Rate != .5 {
		t.Fatalf("first pass = %+v", a)
	}
	if a := got.Attribution; a.Candidates != 4 || a.InheritedCandidates != 2 || a.Defects != 1 ||
		a.Retries["replacement"] != 1 || a.ReviewerLaunches["startup_failed"] != 1 ||
		a.Acceptances != 2 || a.Exceptions != 1 {
		t.Fatalf("attribution = %+v", a)
	}
	if got := successor.Analytics(); got.FirstPass != (FirstPassAcceptance{Status: "unavailable"}) || got.Attribution.Candidates != 0 {
		t.Fatalf("successor double counted originating objectives: %+v", got.FirstPass)
	}
	data, err := json.Marshal(got)
	if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), repo) {
		t.Fatalf("analytics exposed private data: %s (%v)", data, err)
	}
	if after, err := os.ReadFile(ledger); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("analytics changed the ledger: %v", err)
	}
}

func TestAttributionReviewBudgetAcrossRuns(t *testing.T) {
	repo := testRepo(t)
	origin := testRun(t, repo, 5)
	successor, err := Create("successor", repo, 5)
	if err != nil {
		t.Fatal(err)
	}
	reserveTask(t, origin.ID, "work", repo)
	publishAttributionCandidate(t, origin.ID, "work")
	other := attributionWorktree(t, repo, "replacement")
	if _, err := Reserve(successor.ID, Reservation{ID: "work", Tree: other, Replaces: origin.ID + "/work"}); err != nil {
		t.Fatal(err)
	}
	successor = publishAttributionCandidate(t, successor.ID, "work")
	for _, round := range []struct{ run, task, profile string }{
		{origin.ID, "reader-one", "reader-a"},
		{origin.ID, "reader-two", "reader-b"},
		{successor.ID, "reader-three", "reader-c"},
	} {
		tree := attributionWorktree(t, repo, round.task)
		if _, err := Reserve(round.run, Reservation{
			ID: round.task, Tree: tree, Reviews: "work", Producer: AttemptProducer{Profile: round.profile},
		}); err != nil {
			t.Fatal(err)
		}
	}
	req := Reservation{
		ID: "reader-four", Tree: attributionWorktree(t, repo, "reader-four"), Reviews: "work",
		Producer: AttemptProducer{Profile: "reader-d"}, Attribution: AttemptAttribution{Scope: "targeted"},
	}
	if _, err := Reserve(successor.ID, req); err == nil || !strings.Contains(err.Error(), "used 3 review rounds") {
		t.Fatalf("fourth round = %v", err)
	}
	req.OverBudget = "verify the release blocker"
	successor, err = Reserve(successor.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	exceptions := successor.Attribution.Exceptions
	if len(exceptions) != 1 || exceptions[0].Rule != "review_budget_over_limit" ||
		exceptions[0].Authority != operatorAttested || exceptions[0].Reason != req.OverBudget ||
		exceptions[0].CandidateID != successor.Tasks["work"].CandidateID || exceptions[0].Scope != "targeted" {
		t.Fatalf("budget exceptions = %+v", exceptions)
	}
}

func TestAttributionPostAcceptanceBaselines(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 3)
	dep := reserveTask(t, r.ID, "dependency", repo)
	reviewTask(t, r.ID, dep.ID, dep.Start)
	tree := attributionWorktree(t, repo, "child")
	child := reserveTask(t, r.ID, "child", tree, dep.ID)
	reviewTask(t, r.ID, child.ID, child.Start)

	r = reconcileRun(t, r.ID)
	old := r.latestAcceptance(child.ID)
	if len(r.Attribution.PostAcceptanceChecks) != 2 {
		t.Fatalf("initial checks = %+v", r.Attribution.PostAcceptanceChecks)
	}
	dirty := filepath.Join(tree, "new\nfile")
	if err := os.WriteFile(dirty, []byte("untracked"), 0600); err != nil {
		t.Fatal(err)
	}
	r = reconcileRun(t, r.ID)
	checks := r.Attribution.PostAcceptanceChecks
	if c := checks[len(checks)-1]; c.State != "dirty_tree" || c.DirtyPathsCount != 1 || r.Tasks[child.ID].State != "reviewed" {
		t.Fatalf("dirty check = %+v, state = %s", c, r.Tasks[child.ID].State)
	}
	if after := reconcileRun(t, r.ID); len(after.Attribution.PostAcceptanceChecks) != len(checks) || after.UpdatedAt != r.UpdatedAt {
		t.Fatal("duplicate observation rewrote the snapshot")
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "commit", "--allow-empty", "-m", "dependency drift")
	r = reconcileRun(t, r.ID)
	if child := r.Tasks[child.ID]; child.State != "stale" || !strings.Contains(child.StaleReason, "dependency") {
		t.Fatalf("dependent state = %+v", child)
	}
	latest := func(r *Run, acceptance string) PostAcceptanceCheck {
		for i := len(r.Attribution.PostAcceptanceChecks) - 1; i >= 0; i-- {
			if check := r.Attribution.PostAcceptanceChecks[i]; check.AcceptanceID == acceptance {
				return check
			}
		}
		t.Fatal("acceptance check missing")
		return PostAcceptanceCheck{}
	}
	if c := latest(r, old.ID); c.State != "clean" {
		t.Fatalf("dependency-only drift = %+v", c)
	}
	if c := latest(r, r.latestAcceptance(dep.ID).ID); c.State != "changed_head" || c.ObservedRevision == c.AcceptedRevision {
		t.Fatalf("dependency HEAD drift = %+v", c)
	}
	t.Run("Git unavailable", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		unavailable := reconcileRun(t, r.ID)
		if c := latest(unavailable, old.ID); c.State != "unknown" || c.ObservedRevision != "" || c.DirtyPathsCount != 0 {
			t.Fatalf("unavailable checkout = %+v", c)
		}
	})
	reviewTask(t, r.ID, dep.ID, testGit(t, repo, "rev-parse", "HEAD"))
	testGit(t, tree, "commit", "--allow-empty", "-m", "child update")
	reviewTask(t, r.ID, child.ID, testGit(t, tree, "rev-parse", "HEAD"))
	r = reconcileRun(t, r.ID)
	current := r.latestAcceptance(child.ID)
	if current.ID == old.ID || current.Revision == old.Revision || latest(r, current.ID).State != "clean" ||
		latest(r, old.ID).State != "unknown" || len(r.Attribution.Acceptances) != 4 {
		t.Fatalf("acceptance history = %+v", r.Attribution)
	}
}

func TestFirstPassUnknownForReplacementAndBlockingRemediation(t *testing.T) {
	const objective = "origin/work"
	const revision = "0000000000000000000000000000000000000001"
	first := ReviewCandidate{
		AttributionEvent: AttributionEvent{ID: "origin/candidate/1", Order: 1, At: analyticsTime(1), Objective: objective},
		ProducerTask:     "origin/work/1", Revision: revision, Clean: true,
	}
	full := ReviewDisposition{
		AttributionEvent: AttributionEvent{ID: "origin/disposition/3", Order: 3, At: analyticsTime(3), Objective: objective},
		CandidateID:      first.ID, ReviewedRevision: revision, Scope: "full", Decision: "accept", Authority: operatorAttested,
	}
	for _, tc := range []struct {
		name      string
		replaced  bool
		remediate bool
		want      string
	}{
		{name: "ordinary accept", want: "accept"},
		{name: "new candidate before a decision", replaced: true},
		{name: "remediation before a decision", remediate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := objectiveAttribution{
				candidates:   map[string]ReviewCandidate{first.ID: first},
				dispositions: []ReviewDisposition{full},
			}
			if tc.replaced {
				other := first
				other.AttributionEvent = AttributionEvent{ID: "successor/candidate/1", Order: 1, At: analyticsTime(2), Objective: objective}
				other.ProducerTask = "successor/work/1"
				history.candidates[other.ID] = other
			}
			if tc.remediate {
				history.remediation = analyticsTime(2)
			}
			if got := history.firstPassDecision(); got != tc.want {
				t.Fatalf("first pass decision = %q, want %q", got, tc.want)
			}
		})
	}
}
