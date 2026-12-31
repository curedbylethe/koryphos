package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	return directoryIdentity(tree, info)
}

func directoryIdentity(tree string, info os.FileInfo) (worktreeIdentity, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || stat.Ino == 0 {
		return worktreeIdentity{}, fmt.Errorf("cannot identify worktree directory %q", tree)
	}
	return worktreeIdentity{Device: uint64(stat.Dev), Inode: uint64(stat.Ino)}, nil
}

func legacyWorktreeIdentity(repo string, task *Task) (worktreeIdentity, error) {
	identity, err := identifyWorktree(task.Tree)
	if err != nil {
		return identity, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandGitTimeout)
	defer cancel()
	probe := func(dir string, args ...string) (string, error) {
		return commandGit(ctx, dir, args...)
	}
	actual, err := readCheckoutWithGit(task.Tree, probe)
	if err != nil {
		return identity, err
	}
	if !samePath(actual.root, task.Tree) || !samePath(actual.common, repo) || actual.branch != task.Branch {
		return identity, fmt.Errorf("checkout no longer matches the recorded root, repository and branch")
	}
	// A forced worktree add can check out the same branch at the old path
	// while the original checkout of that branch is still registered elsewhere.
	list, err := probe(actual.root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return identity, err
	}
	matches := 0
	for record := range strings.SplitSeq(list, "\x00\x00") {
		fields := strings.Split(record, "\x00")
		if !slices.Contains(fields[1:], "branch refs/heads/"+task.Branch) {
			continue
		}
		path, ok := strings.CutPrefix(fields[0], "worktree ")
		if !ok || !samePath(path, task.Tree) {
			return identity, fmt.Errorf("recorded branch has an ambiguous worktree")
		}
		matches++
	}
	current, err := identifyWorktree(task.Tree)
	if err != nil {
		return identity, err
	}
	if matches != 1 || current != identity {
		return identity, fmt.Errorf("recorded worktree is unregistered or changed during validation")
	}
	return identity, nil
}

type ownershipCheck int

const (
	workerOwnership ownershipCheck = iota
	commandReservation
	commandAcceptance
)

func (r *Run) checkTreeOwnership(tree, access string, check ownershipCheck) (worktreeIdentity, error) {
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
			if samePath(task.Tree, tree) {
				conflict = worktreeHolder(run.ID, task)
				continue
			}
			held := task.TreeIdentity
			if held == (worktreeIdentity{}) {
				if check == commandReservation && sameRepo && task.Command == nil {
					conflict = fmt.Errorf("cannot establish persistent worktree identity: %w", worktreeHolder(run.ID, task))
					continue
				}
				if !sameRepo && check == workerOwnership && task.Command == nil {
					continue
				}
				var err error
				if sameRepo {
					held, err = legacyWorktreeIdentity(run.Repo, task)
				} else {
					held, err = identifyWorktree(task.Tree)
				}
				if err != nil {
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
	return scanRuns(filepath.Dir(r.dir), r, visit, false)
}

// ErrLedgerLoad marks a failure while loading a run ledger.
var ErrLedgerLoad = errors.New("ledger load failed")

type ledgerLoadError struct {
	id  string
	err error
}

func (e ledgerLoadError) Error() string   { return fmt.Sprintf("load run %q: %v", e.id, e.err) }
func (e ledgerLoadError) Unwrap() []error { return []error{ErrLedgerLoad, e.err} }

// PublicLedgerLoadError reports a fixed diagnostic only for pure ledger load failures.
func PublicLedgerLoadError(err error) (string, bool) {
	var messages []string
	var visit func(error) bool
	visit = func(err error) bool {
		switch e := err.(type) {
		case nil:
			return true
		case ledgerLoadError:
			if checkName(e.id) != nil {
				messages = append(messages, "load sibling run: unreadable ledger")
				return true
			}
			class := "unreadable ledger"
			var syntax *json.SyntaxError
			var valueType *json.UnmarshalTypeError
			switch {
			case os.IsPermission(e.err), errors.Is(e.err, os.ErrPermission), errors.Is(e.err, errPrivateMode):
				class = "invalid ledger permissions"
			case errors.Is(e.err, errInvalidLedgerFormat), errors.As(e.err, &syntax), errors.As(e.err, &valueType):
				class = "invalid ledger format"
			case errors.Is(e.err, errInvalidLedgerState):
				class = "invalid ledger state"
			}
			messages = append(messages, fmt.Sprintf("load run %q: %s", e.id, class))
			return true
		case interface{ Unwrap() []error }:
			for _, child := range e.Unwrap() {
				if !visit(child) {
					return false
				}
			}
			return true
		case interface{ Unwrap() error }:
			child := e.Unwrap()
			return child != nil && visit(child)
		default:
			return false
		}
	}
	if !visit(err) || len(messages) == 0 {
		return "", false
	}
	return strings.Join(messages, "; "), true
}

func scanRuns(app string, current *Run, visit func(*Run), keepGoing bool) error {
	entries, err := os.ReadDir(app)
	if err != nil {
		if current == nil && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var failed error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		run := current
		if id := entry.Name(); current == nil || id != current.ID {
			dir := filepath.Join(app, id)
			// A run may be created concurrently before its ledger is renamed into
			// place, and stateHome/opencode holds per-worker harness state rather
			// than runs. A populated run directory with worker/command artifacts
			// but no ledger still signals incomplete run evidence.
			if _, err := os.Lstat(filepath.Join(dir, ledgerName)); errors.Is(err, os.ErrNotExist) {
				populated, popErr := missingLedgerInEstablishedRun(dir)
				if popErr != nil || populated {
					if popErr != nil {
						err = ledgerLoadError{id: id, err: popErr}
					} else {
						err = ledgerLoadError{id: id, err: err}
					}
					if !keepGoing {
						return err
					}
					failed = errors.Join(failed, err)
				}
				continue
			}
			run, err = Load(id)
			if err != nil {
				if _, bounded := err.(ledgerLoadError); !bounded {
					err = ledgerLoadError{id: id, err: err}
				}
				if !keepGoing {
					return err
				}
				failed = errors.Join(failed, err)
				continue
			}
		}
		visit(run)
	}
	return failed
}

func missingLedgerInEstablishedRun(dir string) (bool, error) {
	items, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	for _, item := range items {
		name := item.Name()
		if strings.HasSuffix(name, ".brief") || strings.HasSuffix(name, ".response") ||
			strings.HasSuffix(name, ".argv.json") || strings.HasSuffix(name, ".stdout") ||
			strings.HasSuffix(name, ".stderr") {
			return true, nil
		}
	}
	return false, nil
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
