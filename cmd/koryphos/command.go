package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/curedbylethe/koryphos/internal/runs"
)

func nativeCommand(action, runID, taskID string, args []string) (any, error) {
	set := flags("command " + action)
	switch action {
	case "run":
		tree := set.String("tree", "", "absolute Git worktree root")
		revision := set.String("revision", "", "exact full Git commit ID")
		timeout := set.Duration("timeout", 0, "execution timeout between 1ms and 1h")
		authorized := set.Bool("authorize", false, "authorize this exact program and arguments")
		after := set.String("after", "", "comma-separated accepted dependencies in this run")
		delimiter := slices.Index(args, "--")
		options := args
		if delimiter >= 0 {
			options = args[:delimiter]
		}
		if err := parse(set, options); err != nil {
			return nil, err
		}
		if delimiter < 0 || delimiter == len(args)-1 {
			return nil, errors.New("command run requires -- followed by an absolute program")
		}
		var deps []string
		if *after != "" {
			deps = strings.Split(*after, ",")
			for i := range deps {
				deps[i] = strings.TrimSpace(deps[i])
			}
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		task, err := runs.ExecuteCommand(ctx, runID, runs.CommandRequest{
			ID: taskID, Tree: *tree, Revision: *revision, Args: args[delimiter+1:],
			Deps: deps, Timeout: *timeout, Authorized: *authorized,
		})
		if err != nil {
			return nil, err
		}
		result, err := attemptResult(runID, taskID, nil)
		if err != nil {
			return nil, err
		}
		if task.State == "completed" {
			return result, nil
		}
		code := attentionExit
		switch task.Command.Execution.Failure {
		case "timeout":
			code = 124
		case "cancelled":
			code = 130
		}
		return nil, resultError{error: errors.New(task.Blocker), value: result, code: code}
	case "accept":
		revision := set.String("revision", "", "exact full Git commit ID of the successful result")
		if err := parse(set, args); err != nil {
			return nil, err
		}
		if _, err := runs.AcceptCommand(runID, taskID, *revision); err != nil {
			return nil, err
		}
		return attemptResult(runID, taskID, nil)
	case "recover":
		stopped := set.Bool("confirm-stopped", false, "confirm the command and all descendants have stopped")
		reason := set.String("reason", "", "how you verified execution stopped")
		if err := parse(set, args); err != nil {
			return nil, err
		}
		if _, err := runs.RecoverCommand(runID, taskID, *reason, *stopped); err != nil {
			return nil, err
		}
		return attemptResult(runID, taskID, nil)
	default:
		return nil, fmt.Errorf("unknown command action %q", action)
	}
}
