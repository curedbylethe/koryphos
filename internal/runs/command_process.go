package runs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const (
	commandOutputLimit = 1 << 20
	commandPoll        = 20 * time.Millisecond
	commandGrace       = 250 * time.Millisecond
	commandCleanup     = time.Second
)

type boundedOutput struct {
	data  bytes.Buffer
	limit int
	total int64
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	b.total += int64(len(p))
	b.data.Write(p[:min(len(p), b.limit-b.data.Len())])
	return len(p), nil
}

func (b *boundedOutput) truncated() bool { return b.total > int64(b.data.Len()) }

type commandStream struct {
	read, write *os.File
	collected   chan error
	output      boundedOutput
}

func openCommandStream() (*commandStream, error) {
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stream := &commandStream{read: read, write: write, collected: make(chan error, 1),
		output: boundedOutput{limit: commandOutputLimit}}
	go func() {
		_, err := io.Copy(&stream.output, read)
		stream.collected <- err
	}()
	return stream, nil
}

func (s *commandStream) close() {
	s.write.Close()
	s.read.Close()
}

func (s *commandStream) finish(deadline <-chan struct{}) error {
	select {
	case err := <-s.collected:
		return err
	case <-deadline:
		s.read.Close()
		<-s.collected
		return errors.New("output pipe did not close")
	}
}

func commandGroupGone(pid int) bool {
	return pid > 1 && errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH)
}

func signalCommandGroup(pid int, signal syscall.Signal) error {
	if pid <= 1 || pid == syscall.Getpgrp() {
		return errors.New("invalid command process group")
	}
	err := syscall.Kill(-pid, signal)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// superviseCommand pins the group leader's PID until all signals are sent.
// Group checks after Wait only observe. Recovery never sends signals.
func superviseCommand(ctx context.Context, cmd *exec.Cmd, result *CommandExecution) bool {
	pid := cmd.Process.Pid
	exited, stopWatch, err := watchCommand(pid)
	if err == nil {
		defer stopWatch()
		ticker := time.NewTicker(commandPoll)
		defer ticker.Stop()
		for result.Failure == "" && ctx.Err() == nil {
			var done bool
			done, err = exited()
			if err != nil || done {
				break
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
			}
		}
	}
	if result.Failure == "" && ctx.Err() != nil {
		result.Failure = contextFailure(ctx)
	}
	if result.Failure != "" || err != nil {
		if signalCommandGroup(pid, syscall.SIGTERM) == nil {
			time.Sleep(commandGrace)
		}
	}
	if signalCommandGroup(pid, syscall.SIGKILL) != nil {
		_ = cmd.Process.Kill()
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	deadline := time.Now().Add(commandCleanup)
	timer := time.NewTimer(commandCleanup)
	defer timer.Stop()
	select {
	case waitErr := <-done:
		if state := cmd.ProcessState; state != nil {
			status := state.Sys().(syscall.WaitStatus)
			if status.Signaled() {
				result.Signal = int(status.Signal())
				if result.Failure == "" {
					result.Failure = "signal"
				}
			} else {
				code := state.ExitCode()
				result.ExitCode = &code
				if code != 0 && result.Failure == "" {
					result.Failure = "exit"
				}
			}
		} else if waitErr != nil {
			err = waitErr
		}
	case <-timer.C:
		return false
	}
	for !commandGroupGone(pid) && time.Now().Before(deadline) {
		time.Sleep(commandPoll)
	}
	// macOS can return EPERM for a group with only an exited leader. Verify after Wait.
	return err == nil && commandGroupGone(pid)
}

func contextFailure(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	return "cancelled"
}
