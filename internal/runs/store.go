package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"syscall"
	"time"
)

const ledgerName = "run.json"

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// ErrUnchanged returns the current snapshot without a ledger write.
var ErrUnchanged = errors.New("run unchanged")

func checkName(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid name %q: use 1–128 ASCII letters, digits, dots, underscores or hyphens, starting with a letter or digit", name)
	}
	return nil
}

// Dir returns the absolute path for a run without creating it.
func Dir(id string) (string, error) {
	home, err := stateHome()
	if err != nil {
		return "", err
	}
	return runDir(home, id)
}

func stateHome() (string, error) {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state"), nil
}

func runDir(stateHome, id string) (string, error) {
	if err := checkName(id); err != nil {
		return "", err
	}
	app, err := stateAppDir(stateHome)
	if err != nil {
		return "", err
	}
	return filepath.Join(app, id), nil
}

func stateAppDir(home string) (string, error) {
	if !filepath.IsAbs(home) {
		return "", fmt.Errorf("state home must be absolute: %q", home)
	}
	return filepath.Join(home, "koryphos"), nil
}

// Create initializes a new ledger. Repo records the canonical common Git directory.
func Create(id, repo string, limit int) (*Run, error) {
	dir, err := Dir(id)
	if err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, fmt.Errorf("run limit must be positive")
	}
	common, err := commonDir(repo)
	if err != nil {
		return nil, err
	}
	app := filepath.Dir(dir)
	if err := ensureStateHome(filepath.Dir(app)); err != nil {
		return nil, err
	}
	if err := makePrivateDir(app); err != nil {
		return nil, err
	}
	if err := makePrivateDir(dir); err != nil {
		return nil, err
	}
	lock, err := lockRun(dir)
	if err != nil {
		return nil, err
	}
	defer lock.Close()

	if _, err := os.Lstat(filepath.Join(dir, ledgerName)); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("run %q already exists", id)
	}
	now := time.Now().UTC()
	r := &Run{ID: id, Repo: common, Limit: limit, Tasks: make(map[string]*Task), EventFeed: newEventFeed(), CreatedAt: now, UpdatedAt: now, dir: dir}
	if err := writeRun(dir, r, os.Rename); err != nil {
		return nil, err
	}
	return r, nil
}

// Load reads one complete snapshot. The returned run is independent of later updates.
func Load(id string) (*Run, error) {
	dir, err := Dir(id)
	if err != nil {
		return nil, err
	}
	if err := checkRunDir(dir); err != nil {
		return nil, err
	}
	return readRun(dir, id)
}

// Update serializes a read, change and commit with an exclusive per-run flock.
// A callback error leaves the previous ledger visible.
func Update(id string, change func(*Run) error) (*Run, error) {
	return update(id, change, os.Rename)
}

// UpdateTask applies a task change without rewriting the ledger for an
// unchanged observation.
func UpdateTask(runID, taskID string, change func(*Task) error) (*Task, error) {
	run, err := Update(runID, func(run *Run) error {
		task := run.Tasks[taskID]
		if task == nil {
			return fmt.Errorf("unknown task %q in run %q", taskID, runID)
		}
		before := snapshotTask(task)
		if err := change(task); err != nil {
			return err
		}
		if reflect.DeepEqual(before, *task) {
			return ErrUnchanged
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[taskID], nil
}

// UpdateWithStateLock serializes admission decisions that span multiple runs.
func UpdateWithStateLock(id string, change func(*Run) error) (*Run, error) {
	dir, err := Dir(id)
	if err != nil {
		return nil, err
	}
	if err := checkRunDir(dir); err != nil {
		return nil, err
	}
	lock, err := lockFile(filepath.Join(filepath.Dir(dir), ".reserve.lock"))
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	return Update(id, change)
}

func update(id string, change func(*Run) error, rename func(string, string) error) (*Run, error) {
	dir, err := Dir(id)
	if err != nil {
		return nil, err
	}
	return updateDir(id, dir, change, rename)
}

func updateDir(id, dir string, change func(*Run) error, rename func(string, string) error) (*Run, error) {
	return updateDirContext(context.Background(), id, dir, 0, change, rename)
}

// UpdateContext is for cancellable, side-effect-free observation callbacks.
// A positive lockWait caps one lock attempt; ctx governs the full observation.
func UpdateContext(ctx context.Context, id string, lockWait time.Duration, change func(*Run) error) (*Run, error) {
	dir, err := Dir(id)
	if err != nil {
		return nil, err
	}
	return updateDirContext(ctx, id, dir, lockWait, change, func(from, to string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return os.Rename(from, to)
	})
}

func updateDirContext(ctx context.Context, id, dir string, lockWait time.Duration, change func(*Run) error, rename func(string, string) error) (*Run, error) {
	if change == nil {
		return nil, fmt.Errorf("run update requires a callback")
	}
	if err := checkRunDir(dir); err != nil {
		return nil, err
	}
	lockCtx := ctx
	cancelLock := func() {}
	if lockWait > 0 {
		lockCtx, cancelLock = context.WithTimeout(ctx, lockWait)
	}
	held, err := lockFileContext(lockCtx, filepath.Join(dir, "run.lock"))
	cancelLock()
	if err != nil {
		return nil, err
	}
	defer held.Close()

	r, err := readRun(dir, id)
	if err != nil {
		return nil, err
	}
	repo, created := r.Repo, r.CreatedAt
	before := make(map[string]Task, len(r.Tasks))
	for id, task := range r.Tasks {
		before[id] = snapshotTask(task)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := change(r); err != nil {
		if err == ErrUnchanged {
			return r, nil
		}
		return nil, err
	}
	if r.Repo != repo || r.CreatedAt != created {
		return nil, fmt.Errorf("run repository and creation time are immutable")
	}
	if err := validateRun(r, id); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	r.UpdatedAt = now
	for id, task := range r.Tasks {
		if previous, ok := before[id]; ok && !reflect.DeepEqual(previous, *task) {
			task.UpdatedAt = now
		}
	}
	r.appendEvents(before, now)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := writeRun(dir, r, rename); err != nil {
		return nil, err
	}
	return r, nil
}

func snapshotTask(task *Task) Task {
	snapshot := *task
	snapshot.Deps = slices.Clone(task.Deps)
	if task.Command != nil {
		command := *task.Command
		command.Dependencies = maps.Clone(command.Dependencies)
		snapshot.Command = &command
	}
	snapshot.ExtraRounds = slices.Clone(task.ExtraRounds)
	snapshot.Config = slices.Clone(task.Config)
	snapshot.Terminal = slices.Clone(task.Terminal)
	if task.Handoff != nil {
		handoff := *task.Handoff
		handoff.Paths = slices.Clone(handoff.Paths)
		snapshot.Handoff = &handoff
	}
	snapshot.Attempts = maps.Clone(task.Attempts)
	for id, attempt := range snapshot.Attempts {
		attempt.Evidence.Artifacts = slices.Clone(attempt.Evidence.Artifacts)
		attempt.PriorTurns = slices.Clone(attempt.PriorTurns)
		if attempt.Response != nil {
			response := *attempt.Response
			attempt.Response = &response
		}
		snapshot.Attempts[id] = attempt
	}
	return snapshot
}

func validateRun(r *Run, id string) error {
	if r.ID != id || !filepath.IsAbs(r.Repo) || r.Limit < 1 || r.Tasks == nil {
		return fmt.Errorf("invalid ledger for run %q", id)
	}
	for id, task := range r.Tasks {
		if err := checkName(id); err != nil {
			return err
		}
		if task == nil || task.ID != id {
			return fmt.Errorf("invalid task entry %q", id)
		}
		if task.Command != nil {
			if err := task.validateCommand(); err != nil {
				return fmt.Errorf("invalid command task %q: %w", id, err)
			}
			continue
		}
		switch task.State {
		case "reserved", "active", "uncertain", "blocked", "failed", "reported", "reviewed", "stale", "retired":
		default:
			return fmt.Errorf("invalid state for task %q", id)
		}
	}
	return nil
}

var (
	errInvalidLedgerFormat = errors.New("invalid ledger format")
	errInvalidLedgerState  = errors.New("invalid ledger state")
	errPrivateMode         = errors.New("invalid private file or directory mode")
)

func readRun(dir, id string) (*Run, error) {
	file, err := openPrivate(filepath.Join(dir, ledgerName), syscall.O_RDONLY)
	if err != nil {
		return nil, ledgerLoadError{id: id, err: err}
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, ledgerLoadError{id: id, err: err}
	}
	r := &Run{dir: dir}
	if err := json.Unmarshal(raw, r); err != nil {
		return nil, ledgerLoadError{id: id, err: fmt.Errorf("%w: %w", errInvalidLedgerFormat, err)}
	}
	if err := validateRun(r, id); err != nil {
		return nil, ledgerLoadError{id: id, err: fmt.Errorf("%w: %w", errInvalidLedgerState, err)}
	}
	for _, task := range r.Tasks {
		if task.Command == nil && task.Objective == "" {
			task.Objective = id + "/" + task.ID
		}
		if task.Attempt == 0 {
			task.Attempt = 1
		}
	}
	return r, nil
}

func writeRun(dir string, r *Run, rename func(string, string) error) error {
	file, err := os.CreateTemp(dir, ".run-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := finishFile(file, encoder.Encode(r)); err != nil {
		return err
	}
	if err := rename(file.Name(), filepath.Join(dir, ledgerName)); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("run ledger was renamed but syncing its directory failed: %w", err)
	}
	return nil
}

// finishFile closes even after a write error, and reports a sync or close error
// before the caller can publish a reference to the file.
func finishFile(file *os.File, writeErr error) error {
	if writeErr == nil {
		writeErr = file.Sync()
	}
	return errors.Join(writeErr, file.Close())
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func ensureStateHome(path string) error {
	info, err := os.Stat(path)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("state home component %q is not a directory", path)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(path)
	if err := ensureStateHome(parent); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return syncDir(parent)
}

func makePrivateDir(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := checkPrivateDir(path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func checkPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("expected a private directory at %q: %w", path, errPrivateMode)
	}
	return nil
}

func checkRunDir(dir string) error {
	if err := checkPrivateDir(filepath.Dir(dir)); err != nil {
		return err
	}
	return checkPrivateDir(dir)
}

func openPrivate(path string, flags int) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0) {
		err = fmt.Errorf("expected a private regular file at %q: %w", path, errPrivateMode)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func lockRun(dir string) (*os.File, error) {
	return lockFile(filepath.Join(dir, "run.lock"))
}

func lockFile(path string) (*os.File, error) {
	return lockFileContext(context.Background(), path)
}

func lockFileContext(ctx context.Context, path string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mode := syscall.LOCK_EX
	if ctx.Done() != nil {
		mode |= syscall.LOCK_NB
	}
	file, err := openPrivate(path, syscall.O_RDWR|syscall.O_CREAT)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			file.Close()
			return nil, err
		}
		err := syscall.Flock(int(file.Fd()), mode)
		if mode&syscall.LOCK_NB != 0 && errors.Is(err, syscall.EWOULDBLOCK) {
			timer := time.NewTimer(10 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
			}
			continue
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			file.Close()
			return nil, fmt.Errorf("lock %q: %w", path, err)
		}
		return file, nil
	}
}
