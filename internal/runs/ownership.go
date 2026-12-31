package runs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	readAccess  = "read-only"
	writeAccess = "write"
)

func configuredAccess(config json.RawMessage) string {
	var settings struct {
		Harness string `json:"harness"`
		Sandbox string `json:"sandbox"`
	}
	// Antigravity plan mode can transition into edits after approval.
	if json.Unmarshal(config, &settings) == nil && settings.Harness != "antigravity" {
		switch settings.Sandbox {
		case "read-only", "plan":
			return readAccess
		}
	}
	return writeAccess
}

func (task *Task) access() string {
	if task.Command != nil {
		return writeAccess
	}
	if task.Access == "" {
		return configuredAccess(task.Config)
	}
	return task.Access
}

func (r *Run) checkOwnership(tree, access string) error {
	return r.checkTreeOwnership(tree, access, false)
}

func (r *Run) checkTreeOwnership(tree, access string, command bool) error {
	var conflict error
	err := r.eachRun(func(run *Run) {
		sameRepo := samePath(run.Repo, r.Repo)
		for _, task := range run.Tasks {
			if (sameRepo || command || task.Command != nil) && conflict == nil && task.holdsWorktree() &&
				(access != readAccess || task.access() != readAccess) && samePath(tree, task.Tree) {
				conflict = worktreeHolder(run.ID, task)
			}
		}
	})
	if err != nil {
		return fmt.Errorf("check ownership: %w", err)
	}
	return conflict
}

func (r *Run) eachRun(visit func(*Run)) error {
	app := filepath.Dir(r.dir)
	entries, err := os.ReadDir(app)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		run := r
		if id := entry.Name(); id != r.ID {
			dir := filepath.Join(app, id)
			// A run may be created concurrently, but its first ledger is empty.
			if _, err := os.Lstat(filepath.Join(dir, ledgerName)); errors.Is(err, os.ErrNotExist) {
				continue
			}
			run, err = Load(id)
			if err != nil {
				return fmt.Errorf("load run %q: %w", id, err)
			}
		}
		visit(run)
	}
	return nil
}

func worktreeHolder(runID string, task *Task) error {
	return fmt.Errorf("run %q task %q (%s) holds its worktree and must be reported, retired or stopped first",
		runID, task.ID, task.State)
}

func samePath(a, b string) bool {
	if a == b {
		return true
	}
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}
