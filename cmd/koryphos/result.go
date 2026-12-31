package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
)

type workerResponse struct {
	Run        string    `json:"run"`
	Task       string    `json:"task"`
	Attempt    int       `json:"attempt"`
	Session    string    `json:"session"`
	Turn       string    `json:"turn"`
	ReceivedAt time.Time `json:"received_at"`
	Text       string    `json:"text"`
}

func (c cli) workerResult(runID, taskID string, args []string) (any, error) {
	set := flags("worker result")
	attempt := set.Int("attempt", 0, "attempt number")
	if err := parse(set, args); err != nil {
		return nil, err
	}
	if set.NFlag() != 0 && *attempt <= 0 {
		return nil, errors.New("-attempt must be positive")
	}
	run, err := runs.Load(runID)
	if err != nil {
		return nil, err
	}
	task := run.Tasks[taskID]
	if task == nil {
		return nil, fmt.Errorf("unknown task %q in run %q", taskID, runID)
	}
	if *attempt == 0 {
		*attempt = task.Attempt
	}
	if *attempt == task.Attempt {
		record, _ := recordedTerminal(task)
		task, err = c.awaitResponse(runID, task, record)
		if err != nil {
			return nil, err
		}
	}
	response := task.Attempts[*attempt].Response
	if response == nil {
		return nil, missingResponse(task, *attempt)
	}
	text, err := run.ResponseText(*response)
	if err != nil {
		return nil, err
	}
	return workerResponse{runID, taskID, response.Attempt, response.Session, response.Turn, response.ReceivedAt, text}, nil
}

func (c cli) awaitResponse(runID string, task *runs.Task, record terminalRecord) (*runs.Task, error) {
	if task.Attempts[task.Attempt].Response != nil || !expectsResponse(task, record) {
		return task, nil
	}
	deadline := c.terminal.now().Add(5 * time.Second)
	for c.pause(deadline, 100*time.Millisecond) {
		current, err := loadTask(runID, task.ID)
		if err != nil {
			return nil, err
		}
		if current.Attempt != task.Attempt {
			return nil, fmt.Errorf("worker attempt changed from %d to %d while waiting for a response", task.Attempt, current.Attempt)
		}
		if !sameSnapshot(current, task) {
			record, _ = recordedTerminal(current)
		}
		task = current
		if task.Attempts[task.Attempt].Response != nil || !expectsResponse(task, record) {
			break
		}
	}
	return task, nil
}

func expectsResponse(task *runs.Task, record terminalRecord) bool {
	harness := responseHarness(task, record)
	return record.Turn == finished && (harness == "codex" || harness == "claude")
}

func responseHarness(task *runs.Task, record terminalRecord) string {
	if record.Harness != "" {
		return record.Harness
	}
	return task.ConfiguredHarness()
}

func missingResponse(task *runs.Task, attempt int) error {
	message := fmt.Sprintf("no stored response for task %q attempt %d. worker inspect shows only the screen, which may be cut", task.ID, attempt)
	record, _ := recordedTerminal(task)
	switch harness := responseHarness(task, record); {
	case harness == "opencode":
		message += ". OpenCode has no completion interface"
	case harness == "opencode-native":
		message += ". OpenCode Native has no completion interface"
	case harness == "antigravity":
		message += ". For Antigravity, capture the verified answer from its terminal or conversation, then use worker report -file FILE"
	case attempt == task.Attempt && expectsResponse(task, record):
		message += ". The turn is finished, so the response can still arrive. Try again in a moment"
	}
	return errors.New(message)
}

type resultEvidence struct {
	Attribution     *runs.AttributionSummary `json:"attribution,omitempty"`
	CandidateID     string                   `json:"candidate_id,omitempty"`
	ReviewScope     string                   `json:"review_scope,omitempty"`
	TargetCandidate string                   `json:"target_candidate,omitempty"`
	Cause           string                   `json:"cause,omitempty"`
	Because         string                   `json:"because,omitempty"`
	OperationID     string                   `json:"operation_id,omitempty"`
	SchemaVersion   int                      `json:"schema_version"`
	Run             string                   `json:"run"`
	Task            string                   `json:"task"`
	Attempt         int                      `json:"attempt"`
	Producer        runs.AttemptProducer     `json:"producer"`
	Command         *runs.CommandExecution   `json:"command,omitempty"`
	Outcome         runs.AttemptOutcome      `json:"outcome"`
	Timing          resultTiming             `json:"timing"`
	Revision        resultRevision           `json:"revision"`
	Blockers        runs.AttemptBlockers     `json:"blockers"`
	Artifacts       []runs.ArtifactReference `json:"artifacts"`
	Response        *resultResponse          `json:"response,omitempty"`
	ReportedClaims  *resultClaims            `json:"reported_claims,omitempty"`
	Usage           resultUsage              `json:"usage"`
}

type resultTiming struct {
	runs.AttemptTiming
	Clock     string           `json:"clock"`
	ElapsedMS map[string]int64 `json:"elapsed_ms"`
}

type resultRevision struct {
	Reported string `json:"reported,omitempty"`
	Reserved string `json:"reserved,omitempty"`
	Accepted string `json:"accepted,omitempty"`
}

type resultResponse struct {
	Session    string    `json:"session,omitempty"`
	Turn       string    `json:"turn,omitempty"`
	Terminal   string    `json:"terminal,omitempty"`
	Bytes      int       `json:"bytes"`
	ReceivedAt time.Time `json:"received_at,omitzero"`
}

type resultClaims struct {
	Text   string `json:"text"`
	Source string `json:"source"`
}

type resultUsage struct {
	Tokens       string `json:"tokens"`
	CachedTokens string `json:"cached_tokens"`
	Cost         string `json:"cost"`
	Status       string `json:"status"`
	Basis        string `json:"basis"`
	Reason       string `json:"reason"`
	Coverage     string `json:"coverage"`
}

func attemptResult(runID, taskID string, args []string) (resultEvidence, error) {
	set := flags("result")
	attempt := set.Int("attempt", 0, "positive attempt number (defaults to the current attempt)")
	if err := parse(set, args); err != nil {
		return resultEvidence{}, err
	}
	if set.NFlag() != 0 && *attempt <= 0 {
		return resultEvidence{}, errors.New("-attempt must be positive")
	}
	run, err := runs.Load(runID)
	if err != nil {
		return resultEvidence{}, err
	}
	task := run.Tasks[taskID]
	if task == nil {
		return resultEvidence{}, fmt.Errorf("unknown task %q in run %q", taskID, runID)
	}
	current := task.Attempt
	if *attempt == 0 {
		*attempt = current
	}
	if *attempt > current {
		return resultEvidence{}, fmt.Errorf("unknown attempt %d for task %q in run %q", *attempt, taskID, runID)
	}
	entry := task.Attempts[*attempt]
	evidence := entry.Evidence
	reserved := evidence.ReservedRevision
	if *attempt == 1 && reserved == "" {
		reserved = task.Start
	}
	summary, _ := run.ObjectiveAttribution(task.Objective)
	result := resultEvidence{
		Attribution: summary, CandidateID: evidence.CandidateID, ReviewScope: evidence.ReviewScope,
		TargetCandidate: evidence.TargetCandidate, Cause: evidence.Cause, Because: evidence.Because, OperationID: evidence.OperationID,
		SchemaVersion: 1, Run: run.ID, Task: taskID, Attempt: *attempt,
		Producer: evidence.Producer, Outcome: evidence.Outcome, Blockers: evidence.Blockers,
		Timing: observedTiming(evidence.Timing), Revision: resultRevision{Reserved: reserved, Reported: evidence.ReportedRevision},
		Artifacts: []runs.ArtifactReference{},
		Usage: resultUsage{
			Tokens: "unavailable", CachedTokens: "unavailable", Cost: "unavailable",
			Status: "unavailable", Coverage: "none",
		},
	}
	if task.Command != nil {
		result.Producer.Kind = "command"
	}
	brief := entry.Brief
	var terminal terminalRecord
	if *attempt == current {
		result.Revision.Accepted = task.Reviewed
		if task.Report != "" {
			source := evidence.ReportSource
			if source == "" {
				source = "worker_report"
			}
			result.ReportedClaims = &resultClaims{Text: task.Report, Source: source}
		}
		if task.Command != nil {
			result.Command = &task.Command.Execution
			result.Outcome.State, result.Outcome.StaleFrom = task.State, task.StaleFrom
			result.Blockers = runs.AttemptBlockers{Message: task.Blocker, StaleReason: task.StaleReason}
		} else if result.Producer.Kind == "" || result.Producer.Kind == "worker" {
			if saved, err := recordedTerminal(task); err == nil {
				terminal = saved
			}
			result.Outcome, result.Blockers = workerOutcome(task, terminal)
			brief = task.Brief
		}
	}
	if result.Producer.Kind == "" {
		result.Producer.Kind = "worker"
	}
	switch result.Producer.Kind {
	case "command":
		result.Usage.Basis, result.Usage.Reason = "command_unmeasured", "command_usage_not_measured"
	case "worker":
		result.Usage.Basis, result.Usage.Reason = "unattributed_interactive_session", "interactive_launch_has_no_attributed_usage_receipt"
		if result.Producer.Harness == "" {
			result.Producer.Harness = responseHarness(task, terminal)
		}
	default:
		result.Usage.Basis, result.Usage.Reason = "unattributed_producer", "producer_usage_not_measured"
	}
	addArtifact := func(artifact runs.ArtifactReference) {
		if run.ArtifactAvailable(artifact.Path) {
			result.Artifacts = append(result.Artifacts, artifact)
		}
	}
	if brief != "" {
		addArtifact(runs.ArtifactReference{Kind: "brief", Path: brief})
	}
	if response := entry.Response; response != nil {
		result.Response = &resultResponse{
			Session: response.Session, Turn: response.Turn, Terminal: response.Terminal,
			Bytes: response.Bytes, ReceivedAt: response.ReceivedAt,
		}
		addArtifact(runs.ArtifactReference{Kind: "response", Path: response.File})
	}
	for _, artifact := range evidence.Artifacts {
		addArtifact(artifact)
	}
	return result, nil
}

func workerOutcome(task *runs.Task, terminal terminalRecord) (runs.AttemptOutcome, runs.AttemptBlockers) {
	return runs.AttemptOutcome{
		State: task.State, StaleFrom: task.StaleFrom,
		Dispatch: terminal.Dispatch, Turn: terminal.Turn, Terminal: terminal.ID, TerminalStatus: terminal.Status,
	}, runs.AttemptBlockers{Message: task.Blocker, StaleReason: task.StaleReason}
}

func observedTiming(timing runs.AttemptTiming) resultTiming {
	result := resultTiming{
		AttemptTiming: timing, Clock: "utc_wall", ElapsedMS: make(map[string]int64),
	}
	for _, span := range []struct {
		name     string
		from, to time.Time
	}{
		{"reservation_to_dispatch", timing.ReservedAt, timing.DispatchAt},
		{"dispatch_to_delivery", timing.DispatchAt, timing.Delivered.At},
		{"delivery_to_completion", timing.Delivered.At, timing.Completion.At},
		{"delivery_to_response", timing.Delivered.At, timing.ResponseAt},
		{"report_to_acceptance", timing.ReportedAt, timing.AcceptedAt},
	} {
		if !span.from.IsZero() && !span.to.IsZero() && !span.to.Before(span.from) {
			result.ElapsedMS[span.name] = span.to.Sub(span.from).Milliseconds()
		}
	}
	return result
}
