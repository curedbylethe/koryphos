package runs

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

type AttemptRecord struct {
	Brief      string          `json:"brief,omitempty"`
	Response   *Response       `json:"response,omitempty"`
	PriorTurns []ResponseTurn  `json:"prior_turns,omitempty"`
	Evidence   AttemptEvidence `json:"evidence,omitzero"`
}

type ResponseTurn struct {
	Terminal string `json:"terminal"`
	Session  string `json:"session"`
	Turn     string `json:"turn"`
}

type Response struct {
	Attempt    int       `json:"attempt"`
	Session    string    `json:"session"`
	Turn       string    `json:"turn"`
	Terminal   string    `json:"terminal"`
	File       string    `json:"file"`
	Bytes      int       `json:"bytes"`
	ReceivedAt time.Time `json:"received_at"`
}

func (response Response) identity() ResponseTurn {
	return ResponseTurn{Terminal: response.Terminal, Session: response.Session, Turn: response.Turn}
}

func (record AttemptRecord) HasTurn(turn ResponseTurn) bool {
	return turn.Turn != "" && ((record.Response != nil && record.Response.identity() == turn) ||
		slices.Contains(record.PriorTurns, turn))
}

// UpdateResponse waits for the run lock without a limit, because a lost response
// cannot be read again.
func UpdateResponse(stateHome, id string, change func(*Run) error) error {
	dir, err := runDir(stateHome, id)
	if err != nil {
		return err
	}
	_, err = updateDir(id, dir, change, os.Rename)
	return err
}

func (r *Run) StoreResponse(task *Task, response Response, text string) error {
	path, err := publishPrivateFile(r.dir, task.ID+"-*.response", text)
	if err != nil {
		return err
	}
	response.File = path
	response.Bytes = len(text)
	response.ReceivedAt = time.Now().UTC()
	record := task.Attempts[response.Attempt]
	// A legacy response proves receipt but may already have replaced the first one.
	if record.Response == nil && record.Evidence.Timing.ResponseAt.IsZero() {
		record.Evidence.Timing.ResponseAt = response.ReceivedAt
	}
	if previous := record.Response; previous != nil {
		turn := previous.identity()
		if turn.Turn != "" && turn != response.identity() && !slices.Contains(record.PriorTurns, turn) {
			record.PriorTurns = append(slices.Clone(record.PriorTurns), turn)
		}
	}
	record.Response = &response
	task.SaveAttempt(response.Attempt, record)
	return nil
}

func (r *Run) ResponseText(response Response) (string, error) {
	if filepath.Dir(response.File) != r.dir {
		return "", fmt.Errorf("response file is outside run %q", r.ID)
	}
	file, err := openPrivate(response.File, syscall.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer file.Close()
	text, err := io.ReadAll(file)
	if err == nil && len(text) != response.Bytes {
		err = fmt.Errorf("stored response has an unexpected byte count")
	}
	return string(text), err
}

// SaveAttempt replaces the map so the update's task snapshot can detect changes.
func (task *Task) SaveAttempt(attempt int, record AttemptRecord) {
	updated := make(map[int]AttemptRecord, len(task.Attempts)+1)
	maps.Copy(updated, task.Attempts)
	updated[attempt] = record
	task.Attempts = updated
}
