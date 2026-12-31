package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/curedbylethe/koryphos/internal/runs"
)

func TestNativeCommandAfterFlag(t *testing.T) {
	f := fixture(t, 1)
	mustInvoke(t, f.terminal, "command", "run", "run", "accepted", "-tree", f.repo,
		"-revision", f.revision, "-timeout", "8s", "-authorize", "--", "/usr/bin/true")
	mustInvoke(t, f.terminal, "command", "accept", "run", "accepted", "-revision", f.revision)
	command := []string{"command", "run", "run", "gate", "-tree", f.repo,
		"-revision", f.revision, "-timeout", "8s", "-authorize"}
	worker := []string{"worker", "start", "run", "dependent", "-tree", f.repo, "-brief", f.brief, "-dry-run"}
	for _, args := range [][]string{
		{"-after", "missing", "-after", "accepted"},
		{"-after", "missing", "-after="},
		{"-after="},
		{"-after", "accepted, "},
	} {
		commandArgs := append(slices.Clone(command), args...)
		commandArgs = append(commandArgs, "--", "/usr/bin/true")
		for _, argv := range [][]string{commandArgs, append(slices.Clone(worker), args...)} {
			if code, _, diagnostic := invoke(f.terminal, argv...); code != 1 || !strings.Contains(diagnostic, "-after") {
				t.Errorf("%s %v = (%d, %q)", argv[0], args, code, diagnostic)
			}
		}
	}
	run, err := runs.Load("run")
	if err != nil || len(run.Tasks) != 1 {
		t.Fatalf("invalid -after changed ledger: %+v, %v", run, err)
	}
}

func TestNativeCommandCLI(t *testing.T) {
	f := fixture(t, 1)
	options := func(task string) []string {
		return []string{"command", "run", "run", task, "-tree", f.repo, "-revision", f.revision, "-timeout", "8s"}
	}
	for task, args := range map[string][]string{
		"unauthorized": {"--", "/usr/bin/touch", "unauthorized"},
		"no-delimiter": {"-authorize", "/usr/bin/true"},
		"relative":     {"-authorize", "--", "true"},
		"malformed":    {"-authorize", "--", "/usr/bin/printf", "bad\xff"},
		"short-sha":    {"-revision", f.revision[:12], "-authorize", "--", "/usr/bin/true"},
	} {
		if code, out, _ := invoke(f.terminal, append(options(task), args...)...); code != 1 || out != "" {
			t.Fatalf("%s invocation = %d, %q", task, code, out)
		}
	}
	f.git(t, "checkout", "--detach")
	if code, _, _ := invoke(f.terminal, append(options("detached"), "-authorize", "--", "/usr/bin/true")...); code != 1 {
		t.Fatal("command ran with detached HEAD")
	}
	f.git(t, "checkout", "fixture")
	f.git(t, "config", "filter.test.clean", "touch should-not-run")
	if code, _, diagnostic := invoke(f.terminal, append(options("filter"), "-authorize", "--", "/usr/bin/true")...); code != 1 ||
		!strings.Contains(diagnostic, "configured filters") {
		t.Fatalf("configured filter = (%d, %q)", code, diagnostic)
	}
	f.git(t, "config", "--unset", "filter.test.clean")
	run, err := runs.Load("run")
	if err != nil || len(run.Tasks) != 0 {
		t.Fatalf("refused invocation published a reservation: %+v, %v", run, err)
	}

	t.Setenv("KORYPHOS_TEST_SECRET", "must-not-leak")
	t.Setenv("GIT_DIR", "/does-not-exist")
	t.Setenv("SSH_AUTH_SOCK", "/etc/fake-agent")
	t.Setenv("BASH_ENV", "/etc/fake-startup")
	argv := []string{"-authorize", "--", "/bin/sh", "-c",
		`printf '%s\n' "$@"; printf '\n--env--\n'; /usr/bin/env; if read -r line; then exit 29; fi; printf '\000\377' >&2; head -c 1100000 /dev/zero >&2`,
		"literal", "spaced value", "", "é", "$(touch unexpected)", "--help"}
	code, stdout, diagnostic := invoke(f.terminal, append(options("check"), argv...)...)
	if code != 0 || diagnostic != "" || strings.Contains(stdout, "$(touch unexpected)") {
		t.Fatalf("command run = (%d, %q, %q)", code, stdout, diagnostic)
	}
	var result resultEvidence
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if result.Producer.Kind != "command" || result.Outcome.State != "completed" ||
		result.Command == nil || result.Command.ExitCode == nil || *result.Command.ExitCode != 0 ||
		result.Command.ElapsedMS == nil || result.Revision.Reserved != f.revision || result.Revision.Accepted != "" ||
		result.Command.Before.Status != "clean" || result.Command.Before != result.Command.After ||
		result.Response != nil || result.ReportedClaims != nil || len(result.Artifacts) != 2 {
		t.Fatalf("common result = %+v", result)
	}
	if result.Command.Stderr.Bytes != 1100002 || result.Command.Stderr.Retained != 1<<20 || !result.Command.Stderr.Truncated {
		t.Fatalf("stderr capture = %+v", result.Command.Stderr)
	}

	for _, artifact := range result.Artifacts {
		info, err := os.Stat(artifact.Path)
		if err != nil || info.Mode().Perm() != 0600 || filepath.Dir(artifact.Path) == f.repo {
			t.Fatalf("capture artifact is not private: %+v, %v", artifact, err)
		}
		data, err := os.ReadFile(artifact.Path)
		if err != nil {
			t.Fatal(err)
		}
		switch artifact.Kind {
		case "stderr":
			if len(data) != 1<<20 || !bytes.HasPrefix(data, []byte{0, 255}) {
				t.Fatalf("binary output size = %d", len(data))
			}
		case "stdout":
			prefix := "spaced value\n\né\n$(touch unexpected)\n--help\n\n--env--\n"
			if !bytes.HasPrefix(data, []byte(prefix)) || result.Command.Stdout.Truncated {
				t.Fatalf("literal argv = %q", data)
			}
			env := strings.Split(strings.TrimSpace(string(data[len(prefix):])), "\n")
			// POSIX sh can add its own PWD, SHLVL or _ entries.
			for _, name := range []string{"KORYPHOS_TEST_SECRET=", "GIT_DIR=", "SSH_AUTH_SOCK=", "BASH_ENV="} {
				if slices.ContainsFunc(env, func(value string) bool { return strings.HasPrefix(value, name) }) {
					t.Fatalf("inherited environment: %s", name)
				}
			}
			for _, want := range []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C"} {
				if !slices.Contains(env, want) {
					t.Fatalf("environment lacks %q: %v", want, env)
				}
			}
		default:
			t.Fatalf("unexpected artifact kind %q", artifact.Kind)
		}
	}
	if code, _, _ := invoke(f.terminal, "worker", "review", "run", "check", "-revision", f.revision); code != 1 {
		t.Fatal("worker review bypassed command acceptance")
	}
	code, stdout, diagnostic = invoke(f.terminal, "command", "accept", "run", "check", "-revision", f.revision)
	result = resultEvidence{}
	if code != 0 || json.Unmarshal([]byte(stdout), &result) != nil || result.Revision.Accepted != f.revision ||
		result.Outcome.State != "reviewed" || result.Timing.AcceptedAt.IsZero() {
		t.Fatalf("accept = (%d, %q, %q)", code, stdout, diagnostic)
	}
}
