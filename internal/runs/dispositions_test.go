package runs

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func attributionWorktree(t *testing.T, repo, branch string) string {
	t.Helper()
	tree := filepath.Join(t.TempDir(), branch)
	testGit(t, repo, "worktree", "add", "-b", branch, tree)
	return tree
}

func loadTestRun(t *testing.T, id string) *Run {
	t.Helper()
	r, err := Load(id)
	if err != nil {
		t.Fatal(err)
	}
	return r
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

func TestAttributionReviewerDeliveryScopeAndOperatorAttested(t *testing.T) {
	repo := testRepo(t)
	origin := testRun(t, repo, 8)
	for _, id := range []string{"work", "other"} {
		tree := attributionWorktree(t, repo, id)
		if _, err := Reserve(origin.ID, Reservation{ID: id, Tree: tree}); err != nil {
			t.Fatal(err)
		}
		publishAttributionCandidate(t, origin.ID, id)
	}
	if _, err := Reserve(origin.ID, Reservation{
		ID: "reader", Tree: attributionWorktree(t, repo, "reader"), Reviews: "work",
		Attribution: AttemptAttribution{Scope: "targeted"},
		Producer:    AttemptProducer{Profile: "reader"},
	}); err != nil {
		t.Fatal(err)
	}
	record := func(decision, scope string, findings ...string) error {
		_, err := Update(origin.ID, func(r *Run) error {
			return r.RecordDisposition("work", DispositionRequest{
				Revision: r.Tasks["work"].Start, Decision: decision, Reviewer: "reader",
				Scope: scope, FindingIDs: findings,
			})
		})
		return err
	}
	// An undelivered reviewer cannot create defects or accept conclusively.
	for _, tc := range []struct{ decision, scope string }{
		{"changes_requested", "targeted"}, {"accept", "targeted"},
	} {
		if err := record(tc.decision, tc.scope, "finding-1"); err == nil ||
			!strings.Contains(err.Error(), "no confirmed delivery") {
			t.Fatalf("%s by undelivered reviewer = %v", tc.decision, err)
		}
	}
	origin = updateRun(t, origin.ID, func(r *Run) error {
		reader := r.Tasks["reader"]
		entry := reader.Attempts[reader.Attempt]
		entry.Evidence.Timing.Delivered = Observation{At: time.Now().UTC(), Source: "transport"}
		reader.SaveAttempt(reader.Attempt, entry)
		return nil
	})
	if err := record("changes_requested", "full", "finding-1"); err == nil ||
		!strings.Contains(err.Error(), "conflicts with reviewer scope") {
		t.Fatalf("conflicting scope = %v", err)
	}
	// A response receipt also confirms delivery when transport timing is absent.
	origin = updateRun(t, origin.ID, func(r *Run) error {
		reader := r.Tasks["reader"]
		entry := reader.Attempts[reader.Attempt]
		entry.Evidence.Timing.Delivered = Observation{}
		entry.Response = &Response{Attempt: reader.Attempt}
		reader.SaveAttempt(reader.Attempt, entry)
		return nil
	})
	if err := record("changes_requested", "targeted", "finding-1"); err != nil {
		t.Fatal(err)
	}
	// Operator-attested decisions without a reviewer still work.
	origin = recordAttributionDisposition(t, origin.ID, "other", "accept", "full")
	if len(origin.Attribution.Defects) != 1 {
		t.Fatalf("defects = %+v", origin.Attribution.Defects)
	}
}

func TestAttributionFollowUpInfraRetry(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 3)
	reserveTask(t, r.ID, "work", repo)
	r = updateRun(t, r.ID, func(r *Run) error {
		return r.FollowUp(r.Tasks["work"], "second brief", "", AttemptAttribution{
			Cause: "infra_retry", Because: "evidence-1",
		})
	})
	if len(r.Attribution.Retries) != 1 || r.Attribution.Retries[0].Kind != "follow_up" ||
		r.Attribution.Retries[0].Attempt != 2 {
		t.Fatalf("retries = %+v", r.Attribution.Retries)
	}
	if got := r.Analytics().Attribution; got.Retries["follow_up"] != 1 || got.Retries["replacement"] != 0 ||
		got.Retries["resend"] != 0 {
		t.Fatalf("attribution retries = %+v", got.Retries)
	}
}

func TestAttributionCrossRunRemediationReplacementEscalation(t *testing.T) {
	repo := testRepo(t)
	origin := testRun(t, repo, 8)
	successor, err := Create("successor", repo, 8)
	if err != nil {
		t.Fatal(err)
	}
	tree := attributionWorktree(t, repo, "work")
	if _, err := Reserve(origin.ID, Reservation{ID: "work", Tree: tree}); err != nil {
		t.Fatal(err)
	}
	publishAttributionCandidate(t, origin.ID, "work")
	for _, repair := range []struct{ id, replaces, finding string }{
		{"repair-one", origin.ID + "/work", "finding-1"},
		{"repair-two", successor.ID + "/repair-one", "finding-2"},
	} {
		if _, err := Reserve(successor.ID, Reservation{
			ID: repair.id, Tree: attributionWorktree(t, repo, repair.id), Replaces: repair.replaces,
			Attribution: AttemptAttribution{Cause: "remediation", Because: repair.finding},
		}); err != nil {
			t.Fatal(err)
		}
		updateRun(t, successor.ID, func(r *Run) error {
			r.Tasks[repair.id].State = "failed"
			return nil
		})
	}
	origin = loadTestRun(t, origin.ID)
	if a := origin.Analytics().Attribution; a.RemediationAttempts != 2 || a.Replacements != 2 {
		t.Fatalf("origin remediation/replacements = %+v", a)
	}
	if a := loadTestRun(t, successor.ID).Analytics().Attribution; a.RemediationAttempts != 0 || a.Replacements != 0 || a.Escalations != 0 {
		t.Fatalf("successor double counted: %+v", a)
	}
	reserveReviewer := func(id, because string) {
		t.Helper()
		if _, err := Reserve(origin.ID, Reservation{
			ID: id, Tree: attributionWorktree(t, repo, id), Reviews: "work",
			Attribution: AttemptAttribution{Cause: "review_escalation", Because: because},
		}); err != nil {
			t.Fatal(err)
		}
	}
	reserveReviewer("reader-one", "evidence-1")
	origin = loadTestRun(t, origin.ID)
	if a := origin.Analytics().Attribution; a.Escalations != 1 {
		t.Fatalf("unlinked escalation attempt = %+v", a)
	}
	// An escalate disposition naming this reviewer links the attempt: still one.
	origin = updateRun(t, origin.ID, func(r *Run) error {
		return r.RecordDisposition("work", DispositionRequest{
			Revision: r.Tasks["work"].Start, Decision: "escalate", Reviewer: "reader-one",
		})
	})
	escID := origin.Attribution.Dispositions[len(origin.Attribution.Dispositions)-1].ID
	if a := origin.Analytics().Attribution; a.Escalations != 1 {
		t.Fatalf("linked escalation = %+v", a)
	}
	reserveReviewer("reader-two", escID)
	origin = loadTestRun(t, origin.ID)
	if a := origin.Analytics().Attribution; a.Escalations != 1 {
		t.Fatalf("because-linked escalation = %+v", a)
	}
	reserveReviewer("reader-three", "evidence-2")
	origin = loadTestRun(t, origin.ID)
	if a := origin.Analytics().Attribution; a.Escalations != 2 {
		t.Fatalf("second unlinked escalation = %+v", a)
	}
}

func TestAttributionProducerPrivacy(t *testing.T) {
	h := &objectiveAttribution{candidates: map[string]ReviewCandidate{
		"c1": {ProducerTask: "run/work/1", Profile: "/Users/secret/profile", Harness: "codex",
			Category: "../private", RouteSource: "a/b"},
	}}
	summary := summarizeAttribution(map[string]*objectiveAttribution{"run/work": h})
	if len(summary.Producers) != 1 {
		t.Fatalf("producers = %+v", summary.Producers)
	}
	p := summary.Producers[0]
	if p.Profile != "" || p.Category != "" || p.RouteSource != "" || p.Harness != "codex" || p.Candidates != 1 {
		t.Fatalf("producer dimensions = %+v", p)
	}
}

func TestAttributionWorktreeDirtyStagedRenameWithSpaces(t *testing.T) {
	repo := testRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "old name.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	testGit(t, repo, "add", "old name.txt")
	testGit(t, repo, "commit", "-m", "add file")
	testGit(t, repo, "mv", "old name.txt", "new name.txt")
	if err := os.WriteFile(filepath.Join(repo, "another dirty.txt"), []byte("y"), 0600); err != nil {
		t.Fatal(err)
	}
	dirty, count, err := worktreeDirty(repo)
	if err != nil || !dirty || count != 3 {
		t.Fatalf("worktreeDirty = (%v, %d, %v)", dirty, count, err)
	}
}
