package runs

import (
	"fmt"
	"strings"
)

// Handoff records the Git evidence in the predecessor's worktree at reservation.
type Handoff struct {
	Head  string   `json:"head"`
	Paths []string `json:"paths"`
}

func (r *Run) readHandoff(ref, reviews string) (string, string, *Handoff, error) {
	if ref == "" {
		return "", "", nil, nil
	}
	runID, taskID, qualified := strings.Cut(ref, "/")
	if !qualified {
		runID, taskID = r.ID, ref
	}
	if err := checkName(taskID); err != nil {
		return "", "", nil, fmt.Errorf("invalid replacement %q: %w", ref, err)
	}
	source := r
	if runID != r.ID {
		var err error
		source, err = Load(runID)
		if err != nil {
			return "", "", nil, fmt.Errorf("read replacement run %q: %w", runID, err)
		}
		if !samePath(source.Repo, r.Repo) {
			return "", "", nil, fmt.Errorf("replacement run %q belongs to a different Git repository", runID)
		}
	}
	task := source.Tasks[taskID]
	if task == nil {
		return "", "", nil, fmt.Errorf("unknown replacement task %q in run %q", taskID, runID)
	}
	if task.Command != nil {
		return "", "", nil, fmt.Errorf("command task %q cannot be replaced by a worker", taskID)
	}
	if task.holdsWorktree() {
		return "", "", nil, worktreeHolder(runID, task)
	}
	if task.Reviews != "" && reviews == "" {
		return "", "", nil, fmt.Errorf("task %q is a reviewer. Name the task under review with -reviews, so that the replacement keeps the review rounds", taskID)
	}
	if _, err := r.checkTreeOwnership(task.Tree, readAccess, workerOwnership); err != nil {
		return "", "", nil, err
	}
	ref = runID + "/" + taskID
	handoff, err := snapshotHandoff(task.Tree, r.Repo)
	if err != nil {
		return "", "", nil, fmt.Errorf("read handoff from %q: %w", ref, err)
	}
	return ref, task.Objective, handoff, nil
}

func snapshotHandoff(tree, repo string) (*Handoff, error) {
	root, err := git(tree, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	if !samePath(tree, root) {
		return nil, fmt.Errorf("%q is no longer a worktree root", tree)
	}
	common, err := commonDir(tree)
	if err != nil {
		return nil, err
	}
	if !samePath(common, repo) {
		return nil, fmt.Errorf("worktree %q belongs to a different Git repository", tree)
	}
	head, err := git(tree, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, err
	}
	status, err := git(tree, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--renames", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for status != "" {
		var entry string
		var ok bool
		entry, status, ok = strings.Cut(status, "\x00")
		if !ok || len(entry) < 4 || entry[2] != ' ' {
			return nil, fmt.Errorf("invalid Git status entry in %q", tree)
		}
		paths = append(paths, entry[3:])
		// In NUL-delimited status the destination comes first, then the source.
		if strings.ContainsAny(entry[:2], "RC") {
			entry, status, ok = strings.Cut(status, "\x00")
			if !ok || entry == "" {
				return nil, fmt.Errorf("missing Git status rename source in %q", tree)
			}
			paths = append(paths, entry)
		}
	}
	return &Handoff{Head: head, Paths: paths}, nil
}
