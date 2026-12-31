package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/curedbylethe/koryphos/internal/runs"
)

func receiveTurn(args []string, stdin io.Reader) error {
	if len(args) != 3 && len(args) != 4 {
		return errors.New("expected turn STATE_HOME RUN TASK with a completion payload")
	}
	harness := "claude"
	if len(args) == 4 {
		harness = "codex"
		stdin = strings.NewReader(args[3])
	}
	data, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	var session, turn string
	var message *string
	var input []string
	if harness == "codex" {
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode completion payload: %w", err)
		}
		if event.Type != "agent-turn-complete" {
			return nil
		}
		var payload struct {
			Session string   `json:"thread-id"`
			Turn    string   `json:"turn-id"`
			Input   []string `json:"input-messages"`
			Message *string  `json:"last-assistant-message"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			return fmt.Errorf("decode completion payload: %w", err)
		}
		session, turn, message, input = payload.Session, payload.Turn, payload.Message, payload.Input
	} else {
		var event struct {
			Name string `json:"hook_event_name"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode completion payload: %w", err)
		}
		if event.Name != "Stop" {
			return nil
		}
		var payload struct {
			Session string  `json:"session_id"`
			Turn    string  `json:"prompt_id"`
			Message *string `json:"last_assistant_message"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			return fmt.Errorf("decode completion payload: %w", err)
		}
		session, turn, message = payload.Session, payload.Turn, payload.Message
	}
	if session == "" || message == nil || (harness == "codex" && turn == "") {
		return errors.New("completion payload is missing session, turn or message")
	}

	stateHome, runID, taskID := args[0], args[1], args[2]
	ignored := errors.New("unmatched Codex session")
	err = runs.UpdateSessionResponse(stateHome, runID, func(run *runs.Run) error {
		task := run.Tasks[taskID]
		if task == nil {
			return fmt.Errorf("unknown task %q in run %q", taskID, runID)
		}
		if err := rejectRetired(task); err != nil {
			return err
		}
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		if record.Harness != "" && record.Harness != harness {
			return errors.New("completion payload is from a different harness")
		}
		if task.Session != nil && task.Session.Mode == runs.SessionResumed && session != task.Session.SessionID {
			return errors.New("completion payload is from a different session")
		}
		if err := run.CheckReviewSession(task, session); err != nil {
			return err
		}
		attempt := submittedAttempt(task, record.Dispatch)
		knownSession, foreignSession := false, false
		knownAttempt := 0
		identity := runs.ResponseTurn{Terminal: record.ID, Session: session, Turn: turn}
		for number, entry := range task.Attempts {
			if entry.HasTurn(identity) && (knownAttempt == 0 || number < knownAttempt) {
				knownAttempt = number
			}
			previous := entry.Response
			if previous == nil || previous.Terminal != record.ID {
				continue
			}
			if previous.Session != session {
				foreignSession = true
			} else {
				knownSession = true
			}
		}
		matched := 0
		if harness == "codex" && knownAttempt == 0 {
			matched, err = matchCodexBriefs(task, attempt, input)
			if err != nil {
				return err
			}
		}
		if foreignSession {
			if harness == "codex" && matched == 0 {
				return ignored
			}
			return errors.New("completion payload is from a different session")
		}
		// Once observed, a turn stays with its original attempt across replays.
		if knownAttempt != 0 {
			if knownAttempt > attempt {
				return errors.New("no submitted brief for completion payload")
			}
			attempt = knownAttempt
		} else if harness == "codex" {
			if matched != 0 {
				attempt = matched
			} else if !knownSession {
				return ignored
			}
		}
		if attempt < 1 {
			return errors.New("no submitted brief for completion payload")
		}
		prior := task.Attempts[attempt].Response
		if prior != nil && prior.Turn == turn && prior.Session == session &&
			prior.Terminal == record.ID && prior.Bytes == len(*message) {
			if text, err := run.ResponseText(*prior); err == nil && text == *message {
				return runs.ErrUnchanged
			}
		}
		if err := run.StoreResponse(task, runs.Response{
			Attempt: attempt, Session: session, Turn: turn, Terminal: record.ID,
		}, *message); err != nil {
			return err
		}
		// A repeated turn ID can refresh the response text without proving
		// that the worker's current turn or delivery has changed.
		if attempt == task.Attempt && knownAttempt == 0 {
			record.Turn = finished
			before := record
			if record.Dispatch == sending {
				recordDelivery(task, "response", task.Attempts[attempt].Response.ReceivedAt)
				record.Dispatch = submitted // Only a delivered brief gets an answer.
				applyObservation(task, &record, nil)
			}
			if err := storeTerminal(task, record); err != nil {
				return err
			}
			observeDispatchAttribution(run, task, before)
			return nil
		}
		return nil
	})
	if errors.Is(err, ignored) {
		return nil
	}
	return err
}

func submittedAttempt(task *runs.Task, dispatch string) int {
	switch dispatch {
	case sending, submitted:
		return task.Attempt
	case pending:
		return task.Attempt - 1
	default:
		return 0
	}
}

// matchCodexBriefs returns the newest attempt whose brief the session has
// received, or 0. The input holds the user messages of the session, without the
// oldest ones after a compaction. The briefs of a task are never identical.
func matchCodexBriefs(task *runs.Task, last int, input []string) (int, error) {
	received := make(map[string]bool, len(input))
	for _, message := range input {
		received[strings.TrimSpace(message)] = true
	}
	for attempt := last; attempt > 0; attempt-- {
		brief, err := attemptBrief(task, attempt)
		if err != nil {
			return 0, err // The answer may belong to this lost brief.
		}
		if received[brief] {
			return attempt, nil
		}
	}
	return 0, nil
}

func attemptBrief(task *runs.Task, attempt int) (string, error) {
	path := task.Attempts[attempt].Brief
	if attempt == task.Attempt {
		path = task.Brief
	}
	brief, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read brief for attempt %d: %w", attempt, err)
	}
	return strings.TrimSpace(string(brief)), nil
}

func turnReceiver(runID, taskID string) ([]string, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	dir, err := runs.Dir(runID)
	if err != nil {
		return nil, err
	}
	stateHome := filepath.Dir(filepath.Dir(dir))
	return []string{executable, "turn", stateHome, runID, taskID}, nil
}
