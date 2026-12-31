package runs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

var errInvalidCheckout = errors.New("invalid Git checkout")

type checkout struct {
	root   string
	common string
	branch string
	head   string
	status string
}

func commonDir(dir string) (string, error) {
	return commonDirWithGit(dir, git)
}

func commonDirWithGit(dir string, probe func(string, ...string) (string, error)) (string, error) {
	common, err := probe(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return canonicalDir(common)
}

func readCheckout(dir string) (checkout, error) {
	return readCheckoutWithGit(dir, git)
}

func readCheckoutWithGit(dir string, probe func(string, ...string) (string, error)) (checkout, error) {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return checkout{}, fmt.Errorf("%w: %w", errInvalidCheckout, err)
	}
	if err != nil {
		return checkout{}, err
	}
	if !info.IsDir() {
		return checkout{}, fmt.Errorf("%w: %q is not a directory", errInvalidCheckout, dir)
	}
	top, err := probe(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 128 {
			// A checkout root needs a .git directory or a worktree pointer.
			// A discovery error alone does not establish that it is gone.
			if _, markerErr := os.Lstat(filepath.Join(dir, ".git")); errors.Is(markerErr, os.ErrNotExist) {
				return checkout{}, fmt.Errorf("%w: %w", errInvalidCheckout, err)
			}
		}
		return checkout{}, err
	}
	root, err := canonicalDir(top)
	if err != nil {
		return checkout{}, err
	}
	// Retain confirmed facts even if a later probe is inconclusive.
	actual := checkout{root: root}
	common, err := commonDirWithGit(root, probe)
	if err != nil {
		return actual, err
	}
	actual.common = common
	ref, err := probe(root, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return actual, fmt.Errorf("%w: %w", errInvalidCheckout, err)
		}
		return actual, err
	}
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || branch == "" {
		return actual, fmt.Errorf("%w: HEAD in %q is not a local branch", errInvalidCheckout, root)
	}
	// Read the exact branch ref so a checkout switch cannot substitute the
	// other branch's revision between the two probes. Confirm the branch even
	// if it has no revision yet.
	head, headErr := probe(root, "show-ref", "--verify", "--hash", ref)
	currentRef, err := probe(root, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return actual, err
	}
	if currentRef != ref {
		return actual, fmt.Errorf("HEAD changed in %q from %q to %q during Git probe", root, ref, currentRef)
	}
	if headErr != nil {
		_, probe := probe(root, "show-ref", "--exists", ref)
		var exit *exec.ExitError
		if errors.As(probe, &exit) && exit.ExitCode() == 2 {
			headErr = fmt.Errorf("%w: missing branch ref %s", errInvalidCheckout, ref)
		}
	}
	actual.branch = branch
	actual.head = head
	return actual, headErr
}

func canonicalDir(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func git(dir string, args ...string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("Git directory is required")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	// An inherited Git override must not redirect evidence to another checkout.
	cmd.Env = make([]string, 0)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	// Git status can otherwise refresh and write the index.
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0")
	output, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && len(exit.Stderr) > 0 {
			return "", fmt.Errorf("git %s in %q: %w: %s", args[0], dir, err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("git %s in %q: %w", args[0], dir, err)
	}
	return strings.TrimSuffix(string(output), "\n"), nil
}

func worktreeDirty(dir string) (bool, int, error) {
	status, err := git(dir, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return false, 0, err
	}
	count := 0
	for status != "" {
		var entry string
		var ok bool
		entry, status, ok = strings.Cut(status, "\x00")
		if !ok || len(entry) < 4 || entry[2] != ' ' {
			return false, 0, fmt.Errorf("invalid Git status entry in %q", dir)
		}
		count++
		if strings.ContainsAny(entry[:2], "RC") {
			var source string
			source, status, ok = strings.Cut(status, "\x00")
			if !ok || source == "" {
				return false, 0, fmt.Errorf("missing Git status rename source in %q", dir)
			}
			count++
		}
	}
	return count != 0, count, nil
}
