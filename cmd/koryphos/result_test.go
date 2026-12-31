package main

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

func exportResult(t *testing.T, args ...string) resultEvidence {
	t.Helper()
	code, stdout, stderr := invoke(terminalAPI{}, append([]string{"result", "run", "task"}, args...)...)
	var result resultEvidence
	if err := json.Unmarshal([]byte(stdout), &result); code != 0 || stderr != "" || err != nil {
		t.Fatalf("result = (%d, %q, %q), decode: %v", code, stdout, stderr, err)
	}
	if result.SchemaVersion != 1 || result.Run != "run" || result.Task != "task" {
		t.Fatalf("wrong result identity: %+v", result)
	}
	var wire struct {
		Usage map[string]string `json:"usage"`
	}
	if err := json.Unmarshal([]byte(stdout), &wire); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"tokens": "unavailable", "cached_tokens": "unavailable", "cost": "unavailable",
		"status": "unavailable", "coverage": "none",
	} {
		if got := wire.Usage[key]; got != want {
			t.Errorf("result usage.%s = %q, want %q", key, got, want)
		}
	}
	return result
}

func TestResultInterruptedDispatchAndApproval(t *testing.T) {
	f := fixture(t, 1)
	if err := os.WriteFile(".koryphos.toml", []byte("[profiles.evidence]\nharness = 'codex'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.terminal.start = idleTestWorker
	f.terminal.inspect = sample{state: "idle", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		sendingResult := exportResult(t)
		if sendingResult.Outcome.Dispatch != sending || sendingResult.Timing.DispatchAt.IsZero() ||
			!sendingResult.Timing.Delivered.At.IsZero() {
			t.Fatalf("send began without recorded intent: %+v", sendingResult)
		}
		return terminal, errors.New("interrupted send")
	}
	checkWorkerResult(t, f.terminal, attentionExit, "task", "unconfirmed",
		"worker", "start", "run", "task", "-brief", f.brief, "-profile", "evidence")
	interrupted := exportResult(t)
	if interrupted.Producer != (runs.AttemptProducer{Kind: "worker", Profile: "evidence", Harness: "codex", RouteSource: "explicit_profile"}) ||
		interrupted.Timing.ReservedAt.IsZero() || interrupted.Timing.DispatchAt.IsZero() ||
		!interrupted.Timing.Delivered.At.IsZero() || !interrupted.Timing.Completion.At.IsZero() ||
		interrupted.Outcome.State != "uncertain" || interrupted.Blockers.Message == "" ||
		len(interrupted.Artifacts) != 1 || interrupted.Artifacts[0].Kind != "brief" {
		t.Fatalf("interrupted evidence = %+v", interrupted)
	}

	text := "  Worker says all checks passed.\n"
	deliverTurn(t, codexPayload(t, "session", "recovered", text, "secret prompt"))
	recovered := exportResult(t)
	if recovered.Outcome.Turn != finished || recovered.Outcome.Dispatch != submitted ||
		recovered.Timing.DispatchAt != interrupted.Timing.DispatchAt || recovered.Timing.ResponseAt.IsZero() ||
		recovered.Timing.Delivered.Source != "response" || recovered.Timing.Delivered.At != recovered.Timing.ResponseAt ||
		recovered.Response.ReceivedAt != recovered.Timing.ResponseAt || recovered.ReportedClaims != nil ||
		!recovered.Timing.ReportedAt.IsZero() || !recovered.Timing.AcceptedAt.IsZero() {
		t.Fatalf("recovered evidence = %+v", recovered)
	}
	if recovered.Usage != (resultUsage{
		Tokens: "unavailable", CachedTokens: "unavailable", Cost: "unavailable",
		Status: "unavailable", Coverage: "none", Basis: "unattributed_interactive_session",
		Reason: "interactive_launch_has_no_attributed_usage_receipt",
	}) || readResult(t).Text != text {
		t.Fatalf("unexpected usage or response: %+v", recovered)
	}

	f.terminal.inspect = sample{state: "idle", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	reported := exportResult(t)
	if reported.ReportedClaims == nil || reported.ReportedClaims.Text != text ||
		reported.ReportedClaims.Source != "stored_response" ||
		reported.Timing.ReportedAt.IsZero() || !reported.Timing.AcceptedAt.IsZero() ||
		reported.Revision.Accepted != "" {
		t.Fatalf("report evidence = %+v", reported)
	}
	mustInvoke(t, f.terminal, "worker", "review", "run", "task", "-revision", f.revision)
	accepted := exportResult(t)
	if accepted.Revision.Reserved != f.revision || accepted.Revision.Accepted != f.revision ||
		accepted.Outcome.State != "reviewed" || accepted.Timing.AcceptedAt.IsZero() ||
		accepted.Timing.ReportedAt != reported.Timing.ReportedAt || !accepted.Timing.Completion.At.IsZero() {
		t.Fatalf("review evidence = %+v", accepted)
	}
}

func TestResultKeepsAttemptBoundariesAcrossLateAndRepeatedResponses(t *testing.T) {
	f := submittedFixture(t)
	f.terminal.inspect = sample{state: "done", seq: "12"}.observe
	task, err := (cli{terminal: f.terminal}).followUp("run", mustTask(t, "task"), 2, "second brief", "")
	if err != nil {
		t.Fatal(err)
	}
	first := exportResult(t, "-attempt", "1")
	if first.Timing.Delivered.Source != "transport" || first.Timing.Completion.At.IsZero() ||
		first.Timing.Completion.Turn != finished || first.Outcome.Turn != finished {
		t.Fatalf("archived first attempt = %+v", first)
	}
	deliverTurn(t, codexPayload(t, "session", "late", "first answer", "secret prompt"))
	received := exportResult(t, "-attempt", "1")
	if received.Timing.ResponseAt.IsZero() || received.Timing.Completion != first.Timing.Completion {
		t.Fatalf("late answer overwrote completion: %+v", received)
	}
	if _, err := (cli{terminal: f.terminal}).dispatch("run", task, "second brief"); err != nil {
		t.Fatal(err)
	}
	deliverTurn(t, codexPayload(t, "session", "late", "repeated answer"))
	old := exportResult(t, "-attempt", "1")
	newer := exportResult(t)
	if old.Timing.ResponseAt != received.Timing.ResponseAt || old.Response.Turn != "late" ||
		readResult(t, "-attempt", "1").Text != "repeated answer" ||
		newer.Attempt != 2 || newer.Timing.ReservedAt.IsZero() || newer.Timing.DispatchAt.IsZero() ||
		newer.Response != nil || !newer.Timing.ResponseAt.IsZero() || !newer.Timing.Completion.At.IsZero() {
		t.Fatalf("repeat or second attempt changed attribution: old=%+v new=%+v", old, newer)
	}
}

func TestResultReplayAfterTwoTurnsDoesNotConfirmDelivery(t *testing.T) {
	f := submittedFixture(t)
	deliverTurn(t, codexPayload(t, "session", "first", "first answer", "secret prompt"))
	deliverTurn(t, codexPayload(t, "session", "second", "second answer"))
	first := exportResult(t)

	f.terminal.inspect = sample{state: "done", seq: "12"}.observe
	task, err := (cli{terminal: f.terminal}).followUp("run", mustTask(t, "task"), 2, "second brief", "")
	if err != nil {
		t.Fatal(err)
	}
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		deliverTurn(t, codexPayload(t, "session", "first", "replayed answer"))
		return terminal, errors.New("interrupted send")
	}
	_, err = (cli{terminal: f.terminal}).dispatch("run", task, "second brief")
	var attention resultError
	if !errors.As(err, &attention) || attention.code != attentionExit {
		t.Fatalf("interrupted dispatch = %v", err)
	}
	newer := exportResult(t)
	if newer.Outcome.Dispatch != sending || newer.Outcome.Turn != notStarted ||
		newer.Response != nil || !newer.Timing.Delivered.At.IsZero() {
		t.Fatalf("replayed turn changed the new attempt: %+v", newer)
	}
	if old := exportResult(t, "-attempt", "1"); old.Response == nil || old.Response.Turn != "first" ||
		old.Timing.ResponseAt != first.Timing.ResponseAt || readResult(t, "-attempt", "1").Text != "replayed answer" {
		t.Fatalf("replay did not stay with attempt 1: %+v", old)
	}
}

func TestResultUsesReservationRevisionForEachAttempt(t *testing.T) {
	f := submittedFixture(t)
	f.git(t, "commit", "--allow-empty", "-m", "Worker changes")
	head := f.git(t, "rev-parse", "HEAD")
	f.terminal.inspect = sample{state: "done", seq: "12"}.observe
	task, err := (cli{terminal: f.terminal}).followUp("run", mustTask(t, "task"), 2, "second brief", "")
	if err != nil {
		t.Fatal(err)
	}
	if first, second := exportResult(t, "-attempt", "1"), exportResult(t); task.Start != f.revision ||
		first.Revision.Reserved != f.revision || second.Revision.Reserved != head {
		t.Fatalf("reservation revisions = %q, %q, task start = %q", first.Revision.Reserved, second.Revision.Reserved, task.Start)
	}
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		task.SaveAttempt(2, runs.AttemptRecord{}) // A legacy follow-up had no reservation revision.
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if result := exportResult(t); result.Revision.Reserved != "" {
		t.Fatalf("legacy follow-up acquired a reservation revision: %+v", result.Revision)
	}
}

func TestResultLegacyTerminalDisplayDoesNotDateCompletion(t *testing.T) {
	f := submittedFixture(t)
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.BaselineSequence = ""
		return storeTerminal(task, record)
	}); err != nil {
		t.Fatal(err)
	}
	f.terminal.inspect = sample{state: "done", seq: "10"}.observe
	f.terminal.read = func(transport.Terminal) (string, error) { return "", nil }
	mustInvoke(t, f.terminal, "worker", "inspect", "run", "task")
	if result := exportResult(t); result.Outcome.Turn != finished || !result.Timing.Completion.At.IsZero() {
		t.Fatalf("legacy terminal observation = %+v", result)
	}
}

func TestResultOldAndPartialSnapshots(t *testing.T) {
	f := submittedFixture(t)
	deliverTurn(t, codexPayload(t, "session", "old", "old answer", "secret prompt"))
	run, err := runs.Update("run", func(run *runs.Run) error {
		task := run.Tasks["task"]
		entry := task.Attempts[1]
		entry.Evidence = runs.AttemptEvidence{}
		task.SaveAttempt(1, entry)
		task.Report, task.State = "legacy report", "reported"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	legacy := exportResult(t)
	if legacy.Response == nil || legacy.Response.ReceivedAt.IsZero() || legacy.Timing.AttemptTiming != (runs.AttemptTiming{}) ||
		len(legacy.Timing.ElapsedMS) != 0 || legacy.Outcome.Turn != finished || legacy.Producer.Profile != "" ||
		legacy.ReportedClaims == nil || legacy.ReportedClaims.Text != "legacy report" {
		t.Fatalf("legacy result = %+v", legacy)
	}
	mustInvoke(t, f.terminal, "worker", "review", "run", "task", "-revision", f.revision)
	if err := os.Remove(run.Tasks["task"].Attempts[1].Response.File); err != nil {
		t.Fatal(err)
	}
	partial := exportResult(t)
	if partial.Revision.Accepted != f.revision || partial.Timing.AcceptedAt.IsZero() ||
		!partial.Timing.ReportedAt.IsZero() || len(partial.Timing.ElapsedMS) != 0 ||
		partial.Response == nil || len(partial.Artifacts) != 1 || partial.Artifacts[0].Kind != "brief" {
		t.Fatalf("partial result = %+v", partial)
	}
	for _, args := range [][]string{{"-attempt", "2"}, {"-attempt", "0"}, {"-attempt", "-1"}, {"-attempt", "x"}} {
		code, stdout, stderr := invoke(terminalAPI{}, append([]string{"result", "run", "task"}, args...)...)
		if code == 0 || stdout != "" || stderr == "" {
			t.Fatalf("result %v = (%d, %q, %q)", args, code, stdout, stderr)
		}
	}
	code, stdout, stderr := invoke(terminalAPI{}, "result", "--help")
	if code != 0 || !strings.Contains(stdout, "-attempt int") || stderr != "" {
		t.Fatalf("result help = (%d, %q, %q)", code, stdout, stderr)
	}
}

func TestResultTimingClockGaps(t *testing.T) {
	at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	timing := observedTiming(runs.AttemptTiming{
		ReservedAt: at, DispatchAt: at.Add(time.Second),
		Delivered:  runs.Observation{At: at, Source: "transport"},
		ResponseAt: at, AcceptedAt: at.Add(time.Minute),
	})
	if len(timing.ElapsedMS) != 2 || timing.ElapsedMS["reservation_to_dispatch"] != 1000 {
		t.Fatalf("durations for missing or reversed endpoints: %+v", timing)
	}
	if zero, ok := timing.ElapsedMS["delivery_to_response"]; !ok || zero != 0 {
		t.Fatalf("observed zero duration missing: %+v", timing)
	}
	encoded, err := json.Marshal(timing)
	if err != nil || strings.Contains(string(encoded), "reported_at") || strings.Contains(string(encoded), "0001-01-01") {
		t.Fatalf("missing timestamp serialized: %s (%v)", encoded, err)
	}
}

func TestResultOmitsMissingNestedObservationTimes(t *testing.T) {
	submittedFixture(t)
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		entry := task.Attempts[1]
		entry.Evidence.Timing.Delivered = runs.Observation{Source: "transport"}
		entry.Evidence.Timing.Completion = runs.TurnObservation{Turn: finished}
		task.SaveAttempt(1, entry)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := invoke(terminalAPI{}, "result", "run", "task")
	var result struct {
		Timing struct {
			Delivered  map[string]string
			Completion map[string]string
		}
	}
	if err := json.Unmarshal([]byte(stdout), &result); code != 0 || stderr != "" || err != nil {
		t.Fatalf("result = (%d, %q, %q), decode: %v", code, stdout, stderr, err)
	}
	delivered, completion := result.Timing.Delivered, result.Timing.Completion
	_, hasDeliveryTime := delivered["at"]
	_, hasCompletionTime := completion["at"]
	if hasDeliveryTime || hasCompletionTime || delivered["source"] != "transport" || completion["turn"] != finished {
		t.Fatalf("partial observations = %v, %v", delivered, completion)
	}
}

func TestResultExportsOtherProducerEvidence(t *testing.T) {
	f := fixture(t, 1)
	run, err := runs.Reserve("run", runs.Reservation{
		ID: "task", Tree: f.repo, Brief: "test artifact",
		Producer: runs.AttemptProducer{Kind: "command"},
	})
	if err != nil {
		t.Fatal(err)
	}
	artifact := run.Tasks["task"].Brief
	_, err = runs.UpdateTask("run", "task", func(task *runs.Task) error {
		entry := task.Attempts[1]
		entry.Evidence.Outcome.State = "failed"
		entry.Evidence.Blockers.Message = "observed failure"
		entry.Evidence.Artifacts = []runs.ArtifactReference{{Kind: "stderr", Path: artifact}}
		task.SaveAttempt(1, entry)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result := exportResult(t)
	if result.Producer.Kind != "command" || result.Producer.Harness != "" || result.Command != nil ||
		result.Outcome.State != "failed" || result.Blockers.Message != "observed failure" ||
		result.Response != nil || len(result.Artifacts) != 1 || result.Artifacts[0].Kind != "stderr" {
		t.Fatalf("command result = %+v", result)
	}
	if result.Usage != (resultUsage{
		Tokens: "unavailable", CachedTokens: "unavailable", Cost: "unavailable",
		Status: "unavailable", Coverage: "none", Basis: "command_unmeasured", Reason: "command_usage_not_measured",
	}) {
		t.Fatalf("command producer usage = %+v", result.Usage)
	}
}

func TestResultNativeCommandUsage(t *testing.T) {
	f := fixture(t, 1)
	mustInvoke(t, f.terminal, "command", "run", "run", "task", "-tree", f.repo,
		"-revision", f.revision, "-timeout", "8s", "-authorize", "--", "/usr/bin/true")
	result := exportResult(t)
	if result.Command == nil || result.Usage.Basis != "command_unmeasured" ||
		result.Usage.Reason != "command_usage_not_measured" {
		t.Fatalf("native command usage = %+v", result.Usage)
	}
}
