package runs

import (
	"testing"
	"time"
)

func analyticsTime(ms int) time.Time {
	return time.UnixMilli(1_000_000 + int64(ms)).UTC()
}

func analyticsWorker(profile, harness string, start, end int) AttemptRecord {
	return AttemptRecord{Evidence: AttemptEvidence{
		Producer: AttemptProducer{Kind: "worker", Profile: profile, Harness: harness},
		Timing: AttemptTiming{
			Delivered:  Observation{At: analyticsTime(start), Source: "transport"},
			Completion: TurnObservation{Observation: Observation{At: analyticsTime(end), Source: "terminal"}, Turn: "finished"},
		},
	}}
}

func requireExecution(t *testing.T, got executionSummary, sum, union int64, peak, samples, missing, invalid int) {
	t.Helper()
	requireDuration(t, got.durationSummary, sum, samples, missing, invalid)
	if got.UnionMS == nil || *got.UnionMS != union || got.Peak == nil || *got.Peak != peak {
		t.Errorf("execution overlap = %+v, want union %d and peak %d", got, union, peak)
	}
}

func requireDuration(t *testing.T, got durationSummary, sum int64, samples, missing, invalid int) {
	t.Helper()
	if got.Samples != samples || got.Missing != missing || got.Invalid != invalid ||
		(samples > 0 && (got.SumMS == nil || *got.SumMS != sum)) || (samples == 0 && got.SumMS != nil) {
		t.Errorf("duration = %+v, want sum %d with %d sampled, %d missing, %d invalid", got, sum, samples, missing, invalid)
	}
}

func TestAnalyticsOverlapAndCommandTime(t *testing.T) {
	first := analyticsWorker("writer", "codex", 2, 8)
	first.Evidence.Timing.ReservedAt = analyticsTime(0)
	first.Evidence.Timing.DispatchAt = analyticsTime(1)
	first.Evidence.Timing.ResponseAt = analyticsTime(15)
	first.Evidence.Timing.ReportedAt = analyticsTime(16)
	first.Evidence.Timing.AcceptedAt = analyticsTime(19)
	first.PriorTurns = []ResponseTurn{{Turn: "replayed"}}

	elapsed := int64(3)
	r := Run{ID: "overlap", Limit: 3, CreatedAt: analyticsTime(0), UpdatedAt: analyticsTime(20), Tasks: map[string]*Task{
		"first":  {Attempt: 1, Attempts: map[int]AttemptRecord{1: first}},
		"second": {Attempt: 1, Attempts: map[int]AttemptRecord{1: analyticsWorker("reader", "claude", 4, 10)}},
		"third":  {Attempt: 1, Attempts: map[int]AttemptRecord{1: analyticsWorker("writer", "codex", 10, 12)}},
		"gate": {Attempt: 1, Command: &CommandEvidence{
			StartedAt: analyticsTime(6),
			Execution: CommandExecution{FinishedAt: analyticsTime(14), ElapsedMS: &elapsed},
		}, Attempts: map[int]AttemptRecord{1: {Evidence: AttemptEvidence{
			Producer: AttemptProducer{Kind: "command"},
			Timing:   AttemptTiming{AcceptedAt: analyticsTime(18)},
		}}}},
	}}
	a := r.Analytics()
	requireDuration(t, a.LedgerWall, 20, 1, 0, 0)
	requireExecution(t, a.Execution, 17, 10, 3, 4, 0, 0)
	requireExecution(t, a.Workers.Execution, 14, 10, 2, 3, 0, 0)
	requireExecution(t, a.Verification.Execution, 3, 3, 1, 1, 0, 0)
	requireDuration(t, a.Verification.StartToFinalized, 8, 1, 0, 0)
	requireDuration(t, a.Verification.FinalizedToAccept, 4, 1, 0, 0)
	requireDuration(t, a.Workers.ReservationToDispatch, 1, 1, 2, 0)
	requireDuration(t, a.Workers.DispatchToDelivery, 1, 1, 2, 0)
	requireDuration(t, a.Workers.ReportToAcceptance, 3, 1, 2, 0)
	u := a.Utilization
	if u.AvailableSlotMS == nil || *u.AvailableSlotMS != 60 ||
		u.ObservedFraction == nil || *u.ObservedFraction != 14.0/60 {
		t.Errorf("worker utilization = %+v", u)
	}
	if len(a.Groups) != 2 || a.Groups[0].Profile != "reader" || a.Groups[0].Harness != "claude" ||
		a.Groups[1].Profile != "writer" || a.Groups[1].Harness != "codex" {
		t.Fatalf("producer groups = %+v", a.Groups)
	}
	requireExecution(t, a.Groups[1].Execution, 8, 8, 1, 2, 0, 0)
}

func TestAnalyticsCoverageAndLineage(t *testing.T) {
	legacy := analyticsWorker("", "", 25, 30)
	legacy.Evidence.Timing.Completion = TurnObservation{}
	legacy.Evidence.Timing.ResponseAt = analyticsTime(29)
	reversed := analyticsWorker("writer", "codex", 9, 8)
	reversed.Evidence.Timing.ReservedAt = analyticsTime(7)
	reversed.Evidence.Timing.DispatchAt = analyticsTime(6)

	ended := analyticsWorker("reader", "claude", 3, 5)
	ended.Evidence.Timing.Completion.Turn = "ended"
	retry := analyticsWorker("reader", "claude", 11, 14)
	retry.Evidence.Timing.ReservedAt = analyticsTime(7)
	replyOnly := analyticsWorker("writer", "codex", 14, 14)
	replyOnly.Evidence.Timing.Completion = TurnObservation{}
	replyOnly.Evidence.Timing.ResponseAt = analyticsTime(14)
	replyOnly.Evidence.Timing.Delivered.Source = "response"

	zero := int64(0)
	r := Run{ID: "partial", Limit: 2, CreatedAt: analyticsTime(0), UpdatedAt: analyticsTime(28), Tasks: map[string]*Task{
		"no-history":  {State: "reviewed", Reviewed: "legacy-sha"},
		"legacy":      {Attempt: 2, Attempts: map[int]AttemptRecord{2: legacy}},
		"writer":      {Attempt: 1, State: "retired", Attempts: map[int]AttemptRecord{1: reversed}},
		"replacement": {Attempt: 1, State: "uncertain", Replaces: "prior-run/writer", Attempts: map[int]AttemptRecord{1: replyOnly}},
		"review": {Attempt: 3, State: "failed", Reviews: "writer", Attempts: map[int]AttemptRecord{
			1: ended, 2: retry, 4: analyticsWorker("reader", "claude", 1, 28),
		}},
		"reversed-gate": {Attempt: 1, Command: &CommandEvidence{StartedAt: analyticsTime(21),
			Execution: CommandExecution{ElapsedMS: &zero, FinishedAt: analyticsTime(20)}}},
		"incomplete-gate": {Attempt: 1, Command: &CommandEvidence{StartedAt: analyticsTime(22)}},
	}}
	a := r.Analytics()
	requireExecution(t, a.Workers.Execution, 7, 7, 1, 2, 5, 1)
	requireExecution(t, a.Verification.Execution, 0, 0, 0, 1, 1, 0)
	requireExecution(t, a.Execution, 7, 7, 1, 3, 6, 1)
	requireDuration(t, a.Verification.StartToFinalized, 0, 0, 1, 1)
	requireDuration(t, a.Workers.ReservationToDispatch, 0, 0, 7, 1)
	requireDuration(t, a.Workers.TurnEndToFollowUp, 2, 1, 2, 0)
	if a.Workers.FollowUps != 3 || a.Workers.Replacements != 1 || a.Workers.ReviewRoundsUsed != 2 {
		t.Errorf("lineage = %+v", a.Workers)
	}
	if len(a.Groups) != 3 || a.Groups[0].Profile != "" || a.Groups[0].Harness != "" ||
		a.Groups[1].FollowUps != 1 || a.Groups[1].ReviewRoundsUsed != 2 || a.Groups[2].Replacements != 1 {
		t.Errorf("lineage groups = %+v", a.Groups)
	}
	if a.Utilization.OutsideWindow != 1 || a.Utilization.ObservedFraction != nil {
		t.Errorf("out-of-window utilization = %+v", a.Utilization)
	}
	if a.FirstPass != "unavailable" || a.DependencyWait != "unavailable" ||
		a.Usage != (analyticsUsage{"unavailable", "unavailable", "unavailable"}) {
		t.Errorf("unavailable evidence = %+v", a)
	}
}
