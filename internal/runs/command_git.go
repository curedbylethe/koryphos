package runs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

const commandPath = "PATH=/usr/bin:/bin:/usr/sbin:/sbin"

const gitProbeLimit = 8 << 20

var errCommandCheckout = errors.New("invalid command Git evidence")

func commandGitProgram() string {
	if runtime.GOOS == "darwin" {
		// Prefer a system-installed Git binary over the xcrun shim. Under
		// restricted environments the shim can start Xcode discovery.
		for _, path := range []string{
			"/Library/Developer/CommandLineTools/usr/bin/git",
			"/Applications/Xcode.app/Contents/Developer/usr/bin/git",
		} {
			info, err := os.Stat(path)
			if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
				return path
			}
		}
	}
	return "/usr/bin/git"
}

func commandGit(ctx context.Context, tree string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, commandGitProgram(), append([]string{
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null",
	}, args...)...)
	cmd.Dir = tree
	cmd.Env = []string{commandPath, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1"}
	cmd.WaitDelay = 250 * time.Millisecond
	output := boundedOutput{limit: gitProbeLimit}
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	if output.truncated() {
		return "", fmt.Errorf("git %s exceeded the probe output limit", args[0])
	}
	return strings.TrimSuffix(output.data.String(), "\n"), nil
}

func checkedCommandCheckout(ctx context.Context, tree string) (checkout, error) {
	actual, err := readCheckoutWithGit(tree, func(dir string, args ...string) (string, error) {
		return commandGit(ctx, dir, args...)
	})
	if err != nil {
		return actual, err
	}
	if !samePath(actual.root, tree) {
		return actual, errors.New("pass a worktree root to -tree")
	}
	// Child Git invocations may use the repository's replacement refs.
	replacements, err := commandGit(ctx, actual.root, "for-each-ref", "--count=1", "--format=%(refname)", "refs/replace/")
	if err != nil {
		return actual, err
	}
	if replacements != "" {
		return actual, fmt.Errorf("%w: checkout has Git replacement refs", errCommandCheckout)
	}
	config, err := commandGit(ctx, actual.root, "config", "--includes", "--null", "--name-only", "--list")
	if err != nil {
		return actual, err
	}
	for name := range strings.SplitSeq(config, "\x00") {
		name = strings.ToLower(name)
		if strings.HasPrefix(name, "filter.") || strings.HasSuffix(name, ".promisor") || name == "extensions.partialclone" {
			return actual, errors.New("command Git probes require a checkout without configured filters or promisor remotes")
		}
	}
	index, err := commandGit(ctx, actual.root, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return actual, err
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(index, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		if len(entry) < 9 || entry[1] != ' ' || entry[0] == 'S' || (entry[0] >= 'a' && entry[0] <= 'z') || entry[2:8] == "160000" {
			return actual, errors.New("command Git probes require an index without submodules, skip-worktree or assume-unchanged entries")
		}
	}
	status, err := commandGit(ctx, actual.root, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return actual, err
	}
	if status != "" {
		actual.status = "dirty"
		return actual, fmt.Errorf("%w: worktree is dirty", errCommandCheckout)
	}
	actual.status = "clean"
	return actual, nil
}
