package transport

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ProcessIdentity distinguishes the launched process from a reused PID.
type ProcessIdentity struct {
	PID       int    `json:"pid,omitempty"`
	StartTime string `json:"process_start,omitempty"`
}

// TerminalProcess captures identity while cmux still knows the process.
func TerminalProcess(id string) ProcessIdentity {
	c, err := nightly()
	if err != nil {
		return ProcessIdentity{}
	}
	return c.processIdentity(id, "/bin/ps")
}

func (c cli) processIdentity(id, ps string) ProcessIdentity {
	var process struct{ PID int }
	if !terminalID.MatchString(id) || c.readJSON(&process, "terminal", id, "process", "show") != nil || process.PID <= 0 {
		return ProcessIdentity{}
	}
	start, err := processStart(ps, process.PID)
	if err != nil || start == "" {
		return ProcessIdentity{}
	}
	return ProcessIdentity{PID: process.PID, StartTime: start}
}

// Gone checks whether the saved PID still belongs to the same process.
func (p ProcessIdentity) Gone() (bool, error) {
	return p.GoneContext(context.Background())
}

// GoneContext checks the saved process identity within ctx.
func (p ProcessIdentity) GoneContext(ctx context.Context) (bool, error) {
	return p.goneContext(ctx, "/bin/ps")
}

func (p ProcessIdentity) gone(ps string) (bool, error) {
	return p.goneContext(context.Background(), ps)
}

func (p ProcessIdentity) goneContext(ctx context.Context, ps string) (bool, error) {
	if p.PID <= 0 || p.StartTime == "" {
		return false, errors.New("incomplete process identity")
	}
	start, err := processStartContext(ctx, ps, p.PID)
	return err == nil && start != p.StartTime, err
}

func processStart(ps string, pid int) (string, error) {
	return processStartContext(context.Background(), ps, pid)
}

func processStartContext(parent context.Context, ps string, pid int) (string, error) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, queryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ps, "-o", "lstart=", "-p", strconv.Itoa(pid))
	// Managers can resume a run with a different locale or time zone.
	cmd.Env = append(cmd.Environ(), "LC_ALL=C", "TZ=UTC")
	cmd.WaitDelay = time.Second
	if parent.Done() != nil {
		cmd.WaitDelay = 20 * time.Millisecond
	}
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("ps for PID %d: %w", pid, ctx.Err())
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 && len(exit.Stderr) == 0 {
			return "", nil
		}
		return "", fmt.Errorf("ps for PID %d: %w", pid, err)
	}
	start := strings.TrimSpace(string(out))
	if start == "" {
		return "", fmt.Errorf("ps returned no start time for PID %d", pid)
	}
	return start, nil
}
