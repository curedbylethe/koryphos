package main

import (
	"encoding/json"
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
	if record.Harness == "" {
		var config struct{ Harness string }
		if json.Unmarshal(task.Config, &config) == nil {
			return config.Harness
		}
	}
	return record.Harness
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
