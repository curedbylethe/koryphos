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
	f.terminal.start = idleTestWorker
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
	saved := readTestFile(t, ledger)
	mustInvoke(t, f.terminal, args...)
	if !bytes.Equal(saved, readTestFile(t, ledger)) {
		t.Fatal("operation replay changed the ledger")
	}
	if code, _, stderr := invoke(f.terminal, append(args, "-reason", "different")...); code != 1 || !strings.Contains(stderr, "different payload") {
		t.Fatalf("conflicting operation = exit %d, %s", code, stderr)
	}
	if code, _, stderr := invoke(f.terminal, append(review, "-decision", "accept", "-scope", "full")...); code != 1 ||
		!strings.Contains(stderr, "conclusive full disposition") {
		t.Fatalf("second full disposition = exit %d, %s", code, stderr)
	}

	f.terminal.inspect = sample{state: "done", seq: "21"}.observe
	mustInvoke(t, f.terminal, "worker", "wait", "run", "reviewer")
	mustInvoke(t, f.terminal, "worker", "send", "run", "reviewer", "-next", "2",
		"-brief", nextBrief(t, f.brief, 2), "-review-scope", "targeted", "-candidate", candidate.CandidateID,
		"-cause", "remediation", "-because", "finding-1")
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
