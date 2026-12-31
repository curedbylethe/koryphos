package runs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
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

// A worktree directory keeps its device and inode when Git moves it.
type worktreeIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

func identifyWorktree(tree string) (worktreeIdentity, error) {
	info, err := os.Stat(tree)
	if err != nil {
		return worktreeIdentity{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || stat.Ino == 0 {
		return worktreeIdentity{}, fmt.Errorf("cannot identify worktree directory %q", tree)
	}
	return worktreeIdentity{Device: uint64(stat.Dev), Inode: uint64(stat.Ino)}, nil
}

func (r *Run) checkTreeOwnership(tree, access string, command bool) (worktreeIdentity, error) {
	identity, err := identifyWorktree(tree)
	if err != nil {
		return identity, fmt.Errorf("check ownership: %w", err)
	}
	var conflict error
	err = r.eachRun(func(run *Run) {
		sameRepo := samePath(run.Repo, r.Repo)
		for _, task := range run.Tasks {
			if conflict != nil || !task.holdsWorktree() || (access == readAccess && task.access() == readAccess) {
				continue
			}
			held := task.TreeIdentity
			if held == (worktreeIdentity{}) {
				if !sameRepo && !command && task.Command == nil {
					continue
				}
				var err error
				held, err = identifyWorktree(task.Tree)
				if err != nil {
					// Legacy missing paths are ambiguous within the same repository.
					if sameRepo || (!errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)) {
						conflict = fmt.Errorf("cannot establish worktree identity: %w: %w", worktreeHolder(run.ID, task), err)
					}
					continue
				}
			}
			if held == identity {
				conflict = worktreeHolder(run.ID, task)
			}
		}
	})
	if err != nil {
		return identity, fmt.Errorf("check ownership: %w", err)
	}
	return identity, conflict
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
