package runs

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type AttemptRecord struct {
	Brief    string          `json:"brief,omitempty"`
	Response *Response       `json:"response,omitempty"`
	Evidence AttemptEvidence `json:"evidence,omitzero"`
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
