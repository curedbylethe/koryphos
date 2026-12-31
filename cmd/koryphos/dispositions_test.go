package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

func namedIdleWorker(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
	return transport.Terminal{ID: name, Status: "idle", State: "idle", Sequence: "1"}, nil
}

func TestWorkerAttributionReviewDisposition(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	report := []string{"worker", "report", "run", "task", "-file", f.brief, "-revision"}
	for _, invalid := range []string{f.revision[:12], strings.Repeat("0", 40)} {
		if code, _, _ := invoke(f.terminal, append(report, invalid)...); code != 1 {
			t.Fatalf("report accepted invalid revision %q: exit %d", invalid, code)
		}
	}
	dirty := filepath.Join(f.repo, "untracked")
	if err := os.WriteFile(dirty, []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := invoke(f.terminal, append(report, f.revision)...); code != 1 || !strings.Contains(stderr, "clean working tree") {
		t.Fatalf("dirty report = exit %d, %s", code, stderr)
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, append(report, f.revision)...)
	candidate := mustTask(t, "task")
	if candidate.CandidateID == "" || candidate.ReportedRevision != f.revision {
		t.Fatalf("report candidate = %+v", candidate)
	}
	review := []string{"worker", "review", "run", "task", "-revision", f.revision}
	mustInvoke(t, f.terminal, append(review, "-decision", "escalate", "-reason", "seek a second assessment")...)
	run, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	escID := run.Attribution.Dispositions[0].ID
	dir, err := runs.Dir("run")
	if err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(t.TempDir(), "reviewer")
	f.git(t, "worktree", "add", "-b", "reviewer", tree)
	f.terminal.start = namedIdleWorker
	f.terminal.inspect = sample{state: "done", seq: "20"}.observe
	sends := 0
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		sends++
		if sends == 1 {
			return terminal, transport.ErrNotSent
		}
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "reviewer", "-tree", tree, "-brief", f.brief,
		"-reviews", "task", "-review-scope", "full", "-candidate", f.revision, "-profile", "default",
		"-cause", "review_escalation", "-because", escID)
	run, err = runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	launches, retries := run.Attribution.ReviewerLaunches, run.Attribution.Retries
	if sends != 2 || len(launches) != 1 || launches[0].Outcome != "started" ||
		launches[0].CandidateID != candidate.CandidateID || launches[0].Scope != "full" ||
		launches[0].RouteSource != "explicit_profile" || len(retries) != 1 || retries[0].Kind != "resend" {
		t.Fatalf("launches = %+v, retries = %+v, sends = %d", launches, retries, sends)
	}
	args := append(review, "-decision", "changes-requested", "-reviewer", "reviewer", "-scope", "full",
		"-finding", "finding-1", "-finding", "finding-1", "-op-id", "review-one")
	mustInvoke(t, f.terminal, args...)
	if task := mustTask(t, "task"); task.State != "reported" || task.Reviewed != "" {
		t.Fatalf("changes requested altered acceptance: %+v", task)
	}
	ledger := filepath.Join(dir, "run.json")
	checkReplay := func() {
		t.Helper()
		saved := readTestFile(t, ledger)
		mustInvoke(t, f.terminal, args...)
		if code, _, stderr := invoke(f.terminal, append(args, "-reason", "different")...); code != 1 || !strings.Contains(stderr, "different payload") {
			t.Fatalf("conflicting operation = exit %d, %s", code, stderr)
		}
		if !bytes.Equal(saved, readTestFile(t, ledger)) {
			t.Fatal("operation replay or conflict changed the ledger")
		}
	}
	checkReplay()
	if code, _, stderr := invoke(f.terminal, append(review, "-decision", "accept", "-scope", "full")...); code != 1 ||
		!strings.Contains(stderr, "conclusive full disposition") {
		t.Fatalf("second full disposition = exit %d, %s", code, stderr)
	}

	f.terminal.inspect = sample{state: "done", seq: "21"}.observe
	mustInvoke(t, f.terminal, "worker", "wait", "run", "reviewer")
	f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
		if pending {
			return sample{status: "blocked", state: "blocked", seq: "22"}.observe(terminal, pending)
		}
		return sample{state: "done", seq: "21"}.observe(terminal, pending)
	}
	brief := nextBrief(t, f.brief, 2)
	checkWorkerResult(t, f.terminal, attentionExit, "reviewer", "terminal needs attention",
		"worker", "send", "run", "reviewer", "-next", "2",
		"-brief", brief, "-review-scope", "targeted", "-candidate", candidate.CandidateID,
		"-cause", "remediation", "-because", "finding-1")
	reviewer := mustTask(t, "reviewer")
	record, err := recordedTerminal(reviewer)
	if err != nil || reviewer.Attempt != 2 || record.Dispatch != pending ||
		!reviewer.Attempts[2].Evidence.Timing.Delivered.At.IsZero() {
		t.Fatalf("follow-up was not pending: %+v, %v", reviewer, err)
	}
	checkReplay()
	f.terminal.inspect = sample{state: "idle", seq: "23"}.observe
	mustInvoke(t, f.terminal, "worker", "send", "run", "reviewer", "-brief", brief)
	checkReplay()
	mustInvoke(t, f.terminal, append(review, "-decision", "accept", "-reviewer", "reviewer", "-op-id", "targeted-accept")...)
	mustInvoke(t, f.terminal, append(review, "-decision", "accept", "-reviewer", "reviewer", "-op-id", "targeted-accept")...)
	noReport := exportResult(t, "-attempt", "1")
	if noReport.CandidateID != candidate.CandidateID || noReport.Revision.Reported != f.revision ||
		noReport.Revision.Accepted != f.revision || noReport.Attribution == nil ||
		noReport.Attribution.Defects != 1 || noReport.Attribution.ReviewerLaunches["started"] != 2 ||
		noReport.Attribution.Retries["resend"] != 1 {
		t.Fatalf("result attribution = %+v", noReport)
	}
}

func setReviewerDelivery(t *testing.T, delivered bool) {
	t.Helper()
	if _, err := updateTask("run", "reviewer", func(task *runs.Task) error {
		entry := task.Attempts[task.Attempt]
		if delivered {
			entry.Evidence.Timing.Delivered = runs.Observation{At: time.Now().UTC(), Source: "transport"}
		} else {
			entry.Evidence.Timing.Delivered = runs.Observation{}
			entry.Response = nil
		}
		task.SaveAttempt(task.Attempt, entry)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAttributionReviewerDeliveryScopeAndInfraRetryFollowUp(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-revision", f.revision)
	tree := filepath.Join(t.TempDir(), "reviewer")
	f.git(t, "worktree", "add", "-b", "reviewer", tree)
	f.terminal.start = namedIdleWorker
	f.terminal.inspect = sample{state: "done", seq: "20"}.observe
	mustInvoke(t, f.terminal, "worker", "start", "run", "reviewer", "-tree", tree, "-brief", f.brief,
		"-reviews", "task", "-review-scope", "full", "-candidate", f.revision, "-profile", "default")
	review := []string{"worker", "review", "run", "task", "-revision", f.revision}
	// An undelivered reviewer cannot record a conclusive disposition.
	setReviewerDelivery(t, false)
	for _, decision := range []string{"changes-requested", "accept"} {
		code, _, stderr := invoke(f.terminal, append(review, "-decision", decision,
			"-reviewer", "reviewer", "-scope", "full", "-finding", "finding-1")...)
		if code != 1 || !strings.Contains(stderr, "no confirmed delivery") {
			t.Fatalf("undelivered %s = exit %d, %s", decision, code, stderr)
		}
	}
	setReviewerDelivery(t, true)
	if code, _, stderr := invoke(f.terminal, append(review, "-decision", "changes-requested",
		"-reviewer", "reviewer", "-scope", "targeted", "-finding", "finding-1")...); code != 1 ||
		!strings.Contains(stderr, "conflicts with reviewer scope") {
		t.Fatalf("conflicting scope = exit %d, %s", code, stderr)
	}
	mustInvoke(t, f.terminal, append(review, "-decision", "changes-requested",
		"-reviewer", "reviewer", "-scope", "full", "-finding", "finding-1")...)
	// Operator-attested acceptance without -reviewer still works.
	mustInvoke(t, f.terminal, append(review, "-decision", "accept", "-scope", "targeted")...)
	// An explicit infra_retry follow-up records a follow_up retry, distinct
	// from resend and replacement retries.
	f.terminal.inspect = sample{state: "done", seq: "21"}.observe
	mustInvoke(t, f.terminal, "worker", "wait", "run", "reviewer")
	mustInvoke(t, f.terminal, "worker", "send", "run", "reviewer", "-next", "2",
		"-brief", nextBrief(t, f.brief, 2), "-cause", "infra_retry", "-because", "evidence-1")
	run, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Attribution.Retries) != 1 || run.Attribution.Retries[0].Kind != "follow_up" ||
		run.Attribution.Retries[0].Attempt != 2 {
		t.Fatalf("retries = %+v", run.Attribution.Retries)
	}
	if got := run.Analytics().Attribution; got.Retries["follow_up"] != 1 {
		t.Fatalf("analytics retries = %+v", got.Retries)
	}
}

func TestAttributionReceiptFirstResendRecordedOnce(t *testing.T) {
	submittedFixture(t)
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.Dispatch = sending
		entry := task.Attempts[task.Attempt]
		entry.Evidence.SubmissionRefused = true
		entry.Evidence.Timing.Delivered = runs.Observation{}
		task.SaveAttempt(task.Attempt, entry)
		task.State = "uncertain"
		return storeTerminal(task, record)
	}); err != nil {
		t.Fatal(err)
	}
	// The response receipt confirms delivery before any transport confirmation.
	deliverTurn(t, codexPayload(t, "session", "one", "answer", "secret prompt"))
	countResends := func() int {
		run, err := runs.Load("run")
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, retry := range run.Attribution.Retries {
			if retry.Kind == "resend" {
				count++
			}
		}
		return count
	}
	if count := countResends(); count != 1 {
		t.Fatalf("resend retries after receipt = %d", count)
	}
	// A repeated observation of the same transition never duplicates it.
	if _, err := runs.Update("run", func(run *runs.Run) error {
		observeDispatchAttribution(run, run.Tasks["task"], terminalRecord{Dispatch: sending})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count := countResends(); count != 1 {
		t.Fatalf("resend retries after replay = %d", count)
	}
}

func TestAttributionRunWaitReviewerStartupFailed(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-revision", f.revision)
	tree := filepath.Join(t.TempDir(), "reviewer")
	f.git(t, "worktree", "add", "-b", "reviewer", tree)
	if _, err := runs.Reserve("run", runs.Reservation{
		ID: "reviewer", Tree: tree, Brief: "review brief", Reviews: "task",
		Attribution: runs.AttemptAttribution{Scope: "targeted"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := updateTask("run", "reviewer", func(task *runs.Task) error {
		task.State = "blocked"
		return storeTerminal(task, terminalRecord{
			Terminal: transport.Terminal{ID: "reviewer-terminal", Status: "blocked"},
			Dispatch: pending,
		})
	}); err != nil {
		t.Fatal(err)
	}
	run, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	task := run.Tasks["reviewer"]
	record, err := recordedTerminal(task)
	if err != nil {
		t.Fatal(err)
	}
	record.Status = "exited"
	// This is the observation path run wait applies to probe samples.
	if _, err := runs.Update("run", func(current *runs.Run) error {
		return applyRunProbes(current, []runProbe{{task: task, runStart: run.CreatedAt, record: record}})
	}); err != nil {
		t.Fatal(err)
	}
	run, err = runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	launches := run.Attribution.ReviewerLaunches
	if len(launches) != 1 || launches[0].Outcome != "startup_failed" {
		t.Fatalf("reviewer launches = %+v", launches)
	}
}

func TestAttributionRetireReviewerLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, state, status, dispatch, outcome string
	}{
		{"fresh exit before delivery", "blocked", "blocked", pending, "startup_failed"},
		{"recorded exit with unconfirmed submission", "uncertain", "exited", sending, "unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := submittedFixture(t)
			f.terminal.inspect = sample{state: "done", seq: "11"}.observe
			mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-revision", f.revision)
			tree := filepath.Join(t.TempDir(), "reviewer")
			f.git(t, "worktree", "add", "-b", "reviewer", tree)
			if _, err := runs.Reserve("run", runs.Reservation{
				ID: "reviewer", Tree: tree, Brief: "review brief", Reviews: "task",
				Attribution: runs.AttemptAttribution{Scope: "targeted"},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := updateTask("run", "reviewer", func(task *runs.Task) error {
				task.State = tc.state
				return storeTerminal(task, terminalRecord{
					Terminal: transport.Terminal{ID: "reviewer-terminal", Status: tc.status},
					Dispatch: tc.dispatch,
				})
			}); err != nil {
				t.Fatal(err)
			}
			f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
				terminal.Status = "exited"
				return terminal, nil
			}
			mustInvoke(t, f.terminal, "worker", "retire", "run", "reviewer", "-reason", "worker exited")
			run, err := runs.Load("run")
			if err != nil {
				t.Fatal(err)
			}
			launches := run.Attribution.ReviewerLaunches
			if len(launches) != 1 || launches[0].Outcome != tc.outcome {
				t.Fatalf("reviewer launches = %+v, want one with outcome %q", launches, tc.outcome)
			}
		})
	}
}

func TestWorkerAttributionConfirmStoppedReviewerLaunch(t *testing.T) {
	for _, tc := range []struct {
		dispatch, outcome string
	}{
		{pending, "startup_failed"},
		{sending, "unresolved"},
		{submitted, "started"},
	} {
		t.Run(tc.dispatch, func(t *testing.T) {
			f := submittedFixture(t)
			f.terminal.inspect = sample{state: "done", seq: "11"}.observe
			mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief)
			tree := filepath.Join(t.TempDir(), "reviewer")
			f.git(t, "worktree", "add", "-b", "reviewer", tree)
			if _, err := runs.Reserve("run", runs.Reservation{
				ID: "reviewer", Tree: tree, Brief: "review brief", Reviews: "task",
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := runs.Update("run", func(run *runs.Run) error {
				task := run.Tasks["reviewer"]
				task.State = "uncertain"
				if tc.dispatch == submitted {
					recordDelivery(task, "transport", time.Now().UTC())
				}
				return storeTerminal(task, terminalRecord{
					Terminal: transport.Terminal{ID: "reviewer-terminal", Status: "idle"},
					Dispatch: tc.dispatch,
				})
			}); err != nil {
				t.Fatal(err)
			}
			f.terminal.inspect = sample{status: "exited"}.observe
			f.terminal.read = func(transport.Terminal) (string, error) { return "", nil }
			report := []string{"worker", "report", "run", "reviewer", "-file", f.brief, "-confirm-stopped"}
			for _, args := range [][]string{report, report, {"resume", "run"}, {"worker", "inspect", "run", "reviewer"}} {
				mustInvoke(t, f.terminal, args...)
				run, err := runs.Load("run")
				if err != nil {
					t.Fatal(err)
				}
				launches := run.Attribution.ReviewerLaunches
				if len(launches) != 1 || launches[0].Outcome != tc.outcome {
					t.Fatalf("after %v, reviewer launches = %+v, want outcome %q", args, launches, tc.outcome)
				}
				record, err := recordedTerminal(run.Tasks["reviewer"])
				if err != nil || record.DeliveryUncertain != (tc.dispatch == sending) {
					t.Fatalf("after %v, delivery uncertain = %t, %v", args, record.DeliveryUncertain, err)
				}
			}
		})
	}
}

func TestAttributionReviewEscalationPhaseWithoutReplaces(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-revision", f.revision)
	tree := filepath.Join(t.TempDir(), "reviewer")
	f.git(t, "worktree", "add", "-b", "reviewer", tree)
	f.terminal.start = namedIdleWorker
	f.terminal.inspect = sample{state: "done", seq: "20"}.observe
	base := []string{"worker", "start", "run", "reviewer", "-tree", tree, "-brief", f.brief,
		"-reviews", "task", "-review-scope", "full", "-candidate", f.revision, "-profile", "default",
		"-cause", "review_escalation", "-because", "nonexistent"}
	code, _, stderr := invoke(f.terminal, append(base, "-category", "review", "-phase", "review")...)
	if code != 1 || !strings.Contains(stderr, "requires -replaces") {
		t.Fatalf("explicit phase = exit %d, %s", code, stderr)
	}
	if run, err := runs.Load("run"); err != nil || run.Tasks["reviewer"] != nil {
		t.Fatalf("rejected start created reviewer: %+v, %v", run.Tasks["reviewer"], err)
	}
	// Omitting -phase on an initial reviewer still succeeds.
	mustInvoke(t, f.terminal, base...)
}
