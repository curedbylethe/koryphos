package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	MaxCommandTimeout = time.Hour
	commandGitTimeout = 5 * time.Second
	commandInputLimit = 64 << 10
)

var fullRevision = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

type CommandRequest struct {
	ID, Tree, Revision string
	Args, Deps         []string
	Timeout            time.Duration
	Authorized         bool
}

type CommandEvidence struct {
	RequestFile  string                       `json:"request_file"`
	TimeoutMS    int64                        `json:"timeout_ms"`
	Dependencies map[string]commandDependency `json:"dependencies,omitempty"`
	PID          int                          `json:"pid,omitempty"`
	StartedAt    time.Time                    `json:"started_at,omitzero"`
	Execution    CommandExecution             `json:"execution"`
}

type commandDependency struct {
	Revision   string    `json:"revision"`
	AcceptedAt time.Time `json:"accepted_at,omitzero"`
}

type CommandExecution struct {
	Before     CommandGitEvidence `json:"git_before"`
	After      CommandGitEvidence `json:"git_after,omitzero"`
	FinishedAt time.Time          `json:"finished_at,omitzero"`
	ElapsedMS  *int64             `json:"elapsed_ms,omitempty"`
	ExitCode   *int               `json:"exit_code,omitempty"`
	Signal     int                `json:"signal,omitempty"`
	Failure    string             `json:"failure_class,omitempty"`
	Cleanup    string             `json:"cleanup,omitempty"`
	Stdout     CommandOutput      `json:"stdout,omitzero"`
	Stderr     CommandOutput      `json:"stderr,omitzero"`
}

type CommandGitEvidence struct {
	Tree       string `json:"tree,omitempty"`
	Repository string `json:"repository,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Revision   string `json:"revision,omitempty"`
	Status     string `json:"status,omitempty"`
}

type CommandOutput struct {
	Bytes     int64 `json:"bytes"`
	Retained  int   `json:"retained"`
	Truncated bool  `json:"truncated"`
}

func (c checkout) commandGitEvidence() CommandGitEvidence {
	return CommandGitEvidence{c.root, c.common, c.branch, c.head, c.status}
}

func (task *Task) validateCommand() error {
	command := task.Command
	if task.Attempt != 1 || task.Access != writeAccess || command.RequestFile == "" ||
		command.TimeoutMS < 1 || command.TimeoutMS > MaxCommandTimeout.Milliseconds() ||
		!filepath.IsAbs(task.Tree) || !fullRevision.MatchString(task.Start) || task.Branch == "" ||
		task.Reviews != "" || task.Objective != "" || task.Brief != "" || task.Report != "" ||
		len(task.Config) != 0 || len(task.Terminal) != 0 || command.PID < 0 || command.PID == 1 ||
		len(task.Deps) != len(command.Dependencies) {
		return errors.New("invalid request or worker fields")
	}
	for _, id := range task.Deps {
		if !fullRevision.MatchString(command.Dependencies[id].Revision) {
			return errors.New("invalid dependency evidence")
		}
	}
	state := task.State
	if state == "stale" {
		if task.StaleFrom != "reviewed" {
			return errors.New("only reviewed command evidence can become stale")
		}
		state = task.StaleFrom
	}
	switch state {
	case "uncertain", "active", "failed", "completed", "reviewed":
	default:
		return fmt.Errorf("invalid state %q", state)
	}
	if (state == "completed" || state == "reviewed") && !task.hasCleanCommandResult() {
		return errors.New("successful execution requires clean Git evidence and confirmed cleanup")
	}
	if (state == "reviewed" && task.Reviewed != task.Start) || (state != "reviewed" && task.Reviewed != "") {
		return errors.New("invalid accepted revision")
	}
	return nil
}

// A command reserves the slot before spawn. Its initial uncertain state
// has no saved finalization or cleanup evidence.
func (command *CommandEvidence) hasUnresolvedCleanup() bool {
	result := command.Execution
	return result.Cleanup == "uncertain" || (!result.FinishedAt.IsZero() && result.Cleanup != "confirmed" &&
		result.Cleanup != "operator_confirmed")
}

func (task *Task) hasCleanCommandResult() bool {
	result := task.Command.Execution
	return result.Failure == "" && result.ExitCode != nil && *result.ExitCode == 0 &&
		result.Cleanup == "confirmed" && !result.FinishedAt.IsZero() &&
		result.Before == result.After && result.Before.Revision == task.Start &&
		result.Before.Tree == task.Tree && result.Before.Branch == task.Branch && result.Before.Status == "clean"
}

func (request CommandRequest) validate() (*os.File, error) {
	if !request.Authorized {
		return nil, errors.New("-authorize is required for this invocation")
	}
	if err := checkName(request.ID); err != nil {
		return nil, err
	}
	if request.Timeout < time.Millisecond || request.Timeout > MaxCommandTimeout {
		return nil, errors.New("-timeout must be between 1ms and 1h")
	}
	if !fullRevision.MatchString(request.Revision) {
		return nil, errors.New("-revision must be a full lowercase Git commit ID")
	}
	if !filepath.IsAbs(request.Tree) || !utf8.ValidString(request.Tree) ||
		strings.ContainsAny(request.Tree, "\x00\r\n") || len(request.Tree) > 4096 {
		return nil, errors.New("-tree must be a valid absolute worktree root")
	}
	if len(request.Args) == 0 || !filepath.IsAbs(request.Args[0]) ||
		filepath.Clean(request.Args[0]) != request.Args[0] || len(request.Args) > 1024 {
		return nil, errors.New("pass a literal absolute program and arguments after --")
	}
	size := 0
	for _, arg := range request.Args {
		size += len(arg) + 1
		if size > commandInputLimit || !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return nil, errors.New("command arguments must be valid UTF-8 without NUL and total at most 64 KiB")
		}
	}
	return openCommandExecutable(request.Args[0])
}

func openCommandExecutable(path string) (*os.File, error) {
	program, err := os.OpenFile(path, commandExecutableFlags, 0)
	if err != nil {
		return nil, errors.New("program must be an accessible regular executable")
	}
	if _, err := executableInfo(program); err != nil {
		program.Close()
		return nil, err
	}
	return program, nil
}

func executableInfo(program *os.File) (os.FileInfo, error) {
	info, err := program.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return nil, errors.New("program must be an accessible regular executable")
	}
	return info, nil
}

func pinCommandExecutable(cmd *exec.Cmd, program *os.File) error {
	info, err := executableInfo(program)
	if err != nil {
		return err
	}
	current, err := os.Stat(cmd.Path)
	if err != nil || !os.SameFile(info, current) {
		return errors.New("authorized program changed before spawn")
	}
	return setCommandExecutable(cmd, program, info)
}

func lockCommand(runID, taskID string) (string, *os.File, error) {
	if err := checkName(taskID); err != nil {
		return "", nil, err
	}
	dir, err := Dir(runID)
	if err != nil {
		return "", nil, err
	}
	if err := checkRunDir(dir); err != nil {
		return "", nil, err
	}
	file, err := openPrivate(filepath.Join(dir, ".command-"+taskID+".lock"), syscall.O_RDWR|syscall.O_CREAT)
	if err != nil {
		return "", nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return "", nil, fmt.Errorf("cannot acquire command supervisor lock: %w", err)
	}
	return dir, file, nil
}

func newCommandEvidence(ctx context.Context, run *Run) *gitEvidence {
	e := newEvidence(run)
	e.strict, e.ctx = true, ctx
	return e
}

func dependencySnapshot(task *Task) commandDependency {
	return commandDependency{task.Reviewed, task.Attempts[task.Attempt].Evidence.Timing.AcceptedAt}
}

func (e *gitEvidence) commandDependencies(task *Task, expected map[string]commandDependency) (map[string]commandDependency, error) {
	deps := make(map[string]commandDependency, len(task.Deps))
	for _, id := range task.Deps {
		if err := checkName(id); err != nil {
			return nil, err
		}
		if _, repeated := deps[id]; repeated || id == task.ID {
			return nil, fmt.Errorf("repeated or self dependency %q", id)
		}
		if err := e.reviewed(id); err != nil {
			return nil, fmt.Errorf("dependency %q: %w", id, err)
		}
		entry := dependencySnapshot(e.run.Tasks[id])
		if expected != nil && entry != expected[id] {
			return nil, fmt.Errorf("accepted evidence for dependency %q changed", id)
		}
		if entry.Revision != task.Start {
			if _, err := commandGit(e.ctx, task.Tree, "merge-base", "--is-ancestor", entry.Revision, task.Start); err != nil {
				return nil, fmt.Errorf("could not verify that command revision contains dependency %q", id)
			}
		}
		deps[id] = entry
	}
	return deps, nil
}

// Command admission and acceptance use a strict Git probe with one deadline,
// including all recursive dependencies.
func (e *gitEvidence) commandFresh(task *Task) (CommandGitEvidence, error) {
	actual, err := e.checkout(task.Tree)
	if err == nil && (actual.root != task.Tree || actual.branch != task.Branch) {
		err = fmt.Errorf("task %q worktree or branch changed", task.ID)
	}
	if err == nil && actual.head != task.Start {
		err = fmt.Errorf("task %q requires revision %s, current HEAD is %s", task.ID, task.Start, actual.head)
	}
	if err == nil && task.TreeIdentity != (worktreeIdentity{}) {
		var identity worktreeIdentity
		identity, err = identifyWorktree(actual.root)
		if err == nil && identity != task.TreeIdentity {
			err = fmt.Errorf("task %q worktree directory changed", task.ID)
		}
	}
	if err == nil {
		_, err = e.commandDependencies(task, task.Command.Dependencies)
	}
	return actual.commandGitEvidence(), err
}

func (e *gitEvidence) checkCommandReview(task *Task) error {
	if task.State != "reviewed" || task.Reviewed != task.Start || !task.hasCleanCommandResult() {
		return fmt.Errorf("command task %q has no accepted successful execution", task.ID)
	}
	if !e.strict {
		ctx, cancel := context.WithTimeout(context.Background(), commandGitTimeout)
		defer cancel()
		strict := *e
		strict.strict, strict.ctx = true, ctx
		strict.checkouts = make(map[string]checkoutResult)
		e = &strict
	}
	_, err := e.commandFresh(task)
	return err
}

func reserveCommand(ctx context.Context, runID string, request CommandRequest) (*Run, error) {
	return UpdateWithStateLock(runID, func(run *Run) error {
		if run.Tasks[request.ID] != nil {
			return fmt.Errorf("task %q already exists", request.ID)
		}
		for _, task := range run.Tasks {
			if task.Command != nil && task.holdsWorktree() {
				return fmt.Errorf("run %q command slot is held by task %q", runID, task.ID)
			}
		}
		probe, cancel := context.WithTimeout(ctx, commandGitTimeout)
		defer cancel()
		evidence := newCommandEvidence(probe, run)
		actual, err := evidence.checkout(request.Tree)
		if err != nil {
			return err
		}
		if actual.head != request.Revision {
			return fmt.Errorf("requested revision %s does not match HEAD %s", request.Revision, actual.head)
		}
		identity, err := run.checkTreeOwnership(actual.root, writeAccess, commandReservation)
		if err != nil {
			return err
		}
		state, err := canonicalDir(run.dir)
		if err != nil {
			return err
		}
		if rel, err := filepath.Rel(actual.root, state); err != nil || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return errors.New("command state must be outside the execution worktree")
		}
		now := time.Now().UTC()
		task := &Task{ID: request.ID, Tree: actual.root, TreeIdentity: identity, Branch: actual.branch, Start: actual.head,
			State: "uncertain", Blocker: "launch or completion has not been confirmed",
			Deps: slices.Clone(request.Deps), Access: writeAccess, Attempt: 1, CreatedAt: now, UpdatedAt: now}
		deps, err := evidence.commandDependencies(task, nil)
		if err != nil {
			return err
		}
		// Keep literal arguments out of status, common evidence and error messages.
		payload, err := json.Marshal(struct {
			Args       []string `json:"argv"`
			Authorized bool     `json:"authorized"`
		}{request.Args, request.Authorized})
		if err != nil {
			return err
		}
		path, err := publishPrivateFile(run.dir, request.ID+"-*.argv.json", string(payload))
		if err != nil {
			return err
		}
		task.Command = &CommandEvidence{RequestFile: path, TimeoutMS: request.Timeout.Milliseconds(),
			Dependencies: deps, Execution: CommandExecution{Before: actual.commandGitEvidence()}}
		task.SaveAttempt(1, AttemptRecord{Evidence: AttemptEvidence{
			Producer: AttemptProducer{Kind: "command"}, ReservedRevision: actual.head,
			Timing: AttemptTiming{ReservedAt: now},
		}})
		run.Tasks[task.ID] = task
		return nil
	})
}

func probeCommand(ctx context.Context, run *Run, task *Task) (CommandGitEvidence, error) {
	ctx, cancel := context.WithTimeout(ctx, commandGitTimeout)
	defer cancel()
	return newCommandEvidence(ctx, run).commandFresh(task)
}

// ExecuteCommand runs the authorized argument vector exactly once. A failed
// durable update leaves the last published reservation available for recovery.
func ExecuteCommand(ctx context.Context, runID string, request CommandRequest) (*Task, error) {
	program, err := request.validate()
	if err != nil {
		return nil, err
	}
	defer program.Close()
	dir, lock, err := lockCommand(runID, request.ID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	run, err := reserveCommand(ctx, runID, request)
	if err != nil {
		return nil, err
	}
	task := run.Tasks[request.ID]
	result := task.Command.Execution
	run, err = Load(runID)
	if err != nil {
		return nil, err
	}
	cwd, err := openCommandDirectory(task)
	if err != nil {
		result.Failure, result.Cleanup = "preflight", "confirmed"
		if ctx.Err() != nil {
			result.Failure = contextFailure(ctx)
		}
		return finishCommand(runID, task, result, nil)
	}
	defer cwd.Close()
	before, err := probeCommand(ctx, run, task)
	if before != (CommandGitEvidence{}) {
		result.Before = before
	}
	switch {
	case ctx.Err() != nil:
		result.Failure = contextFailure(ctx)
	case err != nil:
		result.Failure = "preflight"
	}
	if result.Failure != "" {
		result.Cleanup = "confirmed"
		return finishCommand(runID, task, result, nil)
	}
	home, err := os.MkdirTemp(dir, request.ID+"-env-")
	if err != nil {
		result.Failure, result.Cleanup = "setup", "confirmed"
		return finishCommand(runID, task, result, nil)
	}
	streams, cleanup := runCommandProcess(ctx, runID, task, request, cwd, program, home, &result)
	if cleanup {
		_ = os.RemoveAll(home)
	}
	return finishCommand(runID, task, result, streams)
}

func openCommandDirectory(task *Task) (*os.File, error) {
	dir, err := os.OpenFile(task.Tree, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err == nil {
		var identity worktreeIdentity
		identity, err = directoryIdentity(task.Tree, info)
		if err == nil && identity == task.TreeIdentity {
			return dir, nil
		}
	}
	dir.Close()
	return nil, fmt.Errorf("reserved worktree directory could not be verified")
}

func commandDirectory(task *Task, dir *os.File) (string, error) {
	identity, err := identifyWorktree(task.Tree)
	if err != nil || identity != task.TreeIdentity {
		return "", fmt.Errorf("reserved worktree directory changed before spawn")
	}
	var path string
	switch runtime.GOOS {
	case "darwin":
		info, err := dir.Stat()
		if err != nil {
			return "", err
		}
		if pinned, err := directoryIdentity(task.Tree, info); err != nil || pinned != identity {
			return "", fmt.Errorf("pinned worktree directory could not be verified")
		}
		return volumePath(info)
	case "linux":
		// The forked child changes directory before exec closes this descriptor.
		path = fmt.Sprintf("/proc/self/fd/%d", dir.Fd())
	default:
		return "", fmt.Errorf("pinned command directories are unavailable on %s", runtime.GOOS)
	}
	if pinned, err := identifyWorktree(path); err != nil || pinned != identity {
		return "", fmt.Errorf("pinned worktree directory could not be verified")
	}
	return path, nil
}

func runCommandProcess(ctx context.Context, runID string, task *Task, request CommandRequest, cwd, program *os.File, home string, result *CommandExecution) ([]*commandStream, bool) {
	var streams []*commandStream
	result.Cleanup = "confirmed" // Until Start succeeds there is no process to stop.
	for range 2 {
		stream, err := openCommandStream()
		if err != nil {
			result.Failure = "setup"
			for _, opened := range streams {
				opened.close()
				<-opened.collected
			}
			return nil, true
		}
		streams = append(streams, stream)
		defer stream.close()
	}
	cmd := exec.Command(request.Args[0], request.Args[1:]...)
	cmd.Env = []string{commandPath, "LC_ALL=C", "HOME=" + home, "TMPDIR=" + home}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = streams[0].write, streams[1].write
	if ctx.Err() != nil {
		result.Failure = contextFailure(ctx)
		return nil, true
	}
	dir, err := commandDirectory(task, cwd)
	if err != nil {
		result.Failure = "preflight"
		return nil, true
	}
	cmd.Dir = dir
	if err := pinCommandExecutable(cmd, program); err != nil {
		result.Failure = "preflight"
		return nil, true
	}
	started := time.Now()
	execution, cancel := context.WithDeadline(ctx, started.Add(request.Timeout))
	defer cancel()
	if err := cmd.Start(); err != nil {
		result.Failure = "spawn"
		return nil, true
	}
	pid := cmd.Process.Pid
	task.Command.PID, task.Command.StartedAt = pid, started.UTC()
	// Ledger publication can block. Supervision owns its result until it exits.
	supervised := *result
	done := make(chan bool, 1)
	go func() {
		stopped := superviseCommand(execution, cmd, &supervised)
		elapsed := time.Since(started).Milliseconds()
		supervised.ElapsedMS = &elapsed
		done <- stopped
	}()
	for _, stream := range streams {
		stream.write.Close()
	}
	_, err = UpdateTask(runID, task.ID, func(current *Task) error {
		current.State, current.Blocker = "active", ""
		current.Command.PID, current.Command.StartedAt = pid, started.UTC()
		return nil
	})
	if err != nil {
		cancel()
	}
	stopped := <-done
	*result = supervised
	if err != nil {
		result.Failure = "supervisor"
	}

	drain, cancelDrain := context.WithTimeout(context.Background(), commandGrace)
	defer cancelDrain()
	for _, stream := range streams {
		if err := stream.finish(drain.Done()); err != nil {
			stopped = false
		}
	}
	if !stopped || err != nil {
		result.Cleanup = "uncertain"
		if result.Failure == "" {
			result.Failure = "supervisor"
		}
	}
	return streams, stopped
}

func finishCommand(runID string, task *Task, result CommandExecution, streams []*commandStream) (*Task, error) {
	run, err := UpdateWithStateLock(runID, func(run *Run) error {
		current := run.Tasks[task.ID]
		record := current.Attempts[1]
		if len(streams) != 0 {
			current.Command.PID, current.Command.StartedAt = task.Command.PID, task.Command.StartedAt
			after, probeErr := probeCommand(context.Background(), run, current)
			result.After = after
			if (probeErr != nil || result.Before != result.After) && result.Failure == "" {
				result.Failure = "postflight"
			}
			outputs := []*CommandOutput{&result.Stdout, &result.Stderr}
			for i, kind := range []string{"stdout", "stderr"} {
				out := &streams[i].output
				*outputs[i] = CommandOutput{out.total, out.data.Len(), out.truncated()}
				path, err := publishPrivateFile(run.dir, task.ID+"-*."+kind, out.data.String())
				if err != nil {
					if result.Failure == "" {
						result.Failure = "capture"
					}
					continue
				}
				record.Evidence.Artifacts = append(record.Evidence.Artifacts, ArtifactReference{Kind: kind, Path: path})
			}
		}
		result.FinishedAt = time.Now().UTC()
		current.Command.Execution = result
		switch {
		case result.Cleanup != "confirmed":
			current.State, current.Blocker = "uncertain", "verify the command and its descendants stopped before command recover"
		case result.Failure != "":
			current.State, current.Blocker = "failed", "command failed: "+result.Failure
		case current.hasCleanCommandResult():
			current.State, current.Blocker = "completed", ""
		default:
			return errors.New("command completion evidence is incomplete")
		}
		current.SaveAttempt(1, record)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("could not durably record command completion: %w", err)
	}
	return run.Tasks[task.ID], nil
}

func commandTask(run *Run, id string) (*Task, error) {
	task := run.Tasks[id]
	if task == nil || task.Command == nil {
		return nil, fmt.Errorf("no command task %q in run %q", id, run.ID)
	}
	return task, nil
}

func AcceptCommand(runID, taskID, revision string) (*Task, error) {
	run, err := UpdateWithStateLock(runID, func(run *Run) error {
		task, err := commandTask(run, taskID)
		if err != nil {
			return err
		}
		if task.State != "completed" || !task.hasCleanCommandResult() || revision != task.Start {
			return errors.New("acceptance requires a completed successful clean execution and its exact revision")
		}
		if _, err := run.checkTreeOwnership(task.Tree, writeAccess, commandAcceptance); err != nil {
			return err
		}
		if _, err := probeCommand(context.Background(), run, task); err != nil {
			return err
		}
		task.State, task.Reviewed = "reviewed", revision
		record := task.Attempts[1]
		record.Evidence.Timing.AcceptedAt = time.Now().UTC()
		task.SaveAttempt(1, record)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[taskID], nil
}

func RecoverCommand(runID, taskID, reason string, confirmed bool) (*Task, error) {
	if !confirmed || len(reason) > 1024 || strings.TrimSpace(reason) == "" {
		return nil, errors.New("recovery requires -confirm-stopped and a nonempty -reason of at most 1024 bytes")
	}
	_, lock, err := lockCommand(runID, taskID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	return UpdateTask(runID, taskID, func(task *Task) error {
		if task.Command == nil || !task.holdsWorktree() {
			return errors.New("recovery requires a command with unresolved execution")
		}
		if pid := task.Command.PID; pid != 0 && !commandGroupGone(pid) {
			return errors.New("recorded command process group still exists or cannot be verified")
		}
		task.State, task.Blocker = "failed", "manager confirmed command stopped: "+strings.TrimSpace(reason)
		if task.Command.Execution.Failure == "" {
			task.Command.Execution.Failure = "unknown"
		}
		task.Command.Execution.Cleanup = "operator_confirmed"
		return nil
	})
}
