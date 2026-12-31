package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/curedbylethe/koryphos/internal/profile"
	"github.com/curedbylethe/koryphos/internal/runs"
)

const exitHelp = `Exit codes
  0    Command completed. Worker wait finished a turn. Run wait delivered a batch.
  1    Command error.
  3    Worker needs attention or command execution failed.
  124  Deadline passed while waiting for a worker, waiting on a run, or running a command.
  130  Command execution or run wait interrupted.
Worker attention and worker wait deadlines include the task on stdout. Run wait deadlines include the current event envelope on stdout. Command execution failures with saved evidence include the result on stdout.`

type helpTopic struct {
	name, positionals, description string
	hasFlags                       bool
}

var helpTopics = []helpTopic{
	{"help", "", "Print the command summary as JSON.", false},
	{"version", "", "Print the installed version.", false},
	{"init", "", "Create a project configuration file.", false},
	{"doctor", "", "Check the local terminal connection, a worker profile, or the standard engineering setup.", true},
	{"profiles", "", "List worker profiles or preview a route.", false},
	{"profiles list", "", "List the available worker profiles.", true},
	{"profiles route", "", "Preview routing and local preflight without launching a worker.", true},
	{"skill", "", "Use skill install to copy the companion skill.", false},
	{"skill install", "DIR", "Install the companion skill in a new directory.", false},
	{"run", "", "Create a run or observe run-wide events.", false},
	{"run create", "RUN", "Create a run in the current Git repository.", true},
	{"run events", "RUN", "Read current actions and committed events as compact JSON.", true},
	{"run wait", "RUN", "Wait for a run-wide supervision batch as compact JSON.", true},
	{"status", "RUN", "Show the saved run and its objectives.", false},
	{"resume", "RUN", "Check the run against Git and the terminal session.", false},
	{"analytics", "RUN", "Summarize saved run timing and evidence coverage as JSON.", false},
	{"command", "", "Run and accept authorized verification commands.", false},
	{"command run", "RUN TASK", "Run a literal absolute program after --. Pass -authorize for this invocation. The environment contains only PATH=/usr/bin:/bin:/usr/sbin:/sbin, LC_ALL=C, and private HOME and TMPDIR. Stdin is closed to input.", true},
	{"command accept", "RUN TASK", "Accept a successful command result at its current clean revision.", true},
	{"command recover", "RUN TASK", "Release an unresolved reservation after confirming the command and its descendants stopped.", true},
	{"result", "RUN TASK", "Export saved evidence for an attempt as versioned JSON.", true},
	{"worker", "", "Use a worker subcommand to supervise a task.", false},
	{"worker start", "RUN TASK", "Start a fresh worker, optionally targeting a review candidate or -resume-from [RUN/]TASK.", true},
	{"worker send", "RUN TASK", "Send a pending brief or reserve the next attempt and review scope.", true},
	{"worker wait", "RUN TASK", "Wait for a worker turn to finish or need attention.", true},
	{"worker inspect", "RUN TASK", "Show the worker's terminal state and screen.", false},
	{"worker result", "RUN TASK", "Read the stored final response for an attempt.", true},
	{"worker report", "RUN TASK", "Record a report and optionally publish a clean -revision candidate.", true},
	{"worker review", "RUN TASK", "Record a review disposition at a verified Git revision.", true},
	{"worker retire", "RUN TASK", "Release a worker's slot and worktree reservation.", true},
	{"turn", "STATE_HOME RUN TASK", "Store a harness response from stdin (internal).", false},
}

func (topic helpTopic) usageLine() string {
	line := "koryphos " + topic.name
	if topic.positionals != "" {
		line += " " + topic.positionals
	}
	if topic.hasFlags {
		line += " [flags]"
	}
	if topic.name == "command run" {
		line += " -- /absolute/program [args...]"
	}
	return line
}

func usage() string {
	var out strings.Builder
	fmt.Fprintln(&out, "koryphos COMMAND [arguments]")
	fmt.Fprintln(&out, "Supervise local coding agents in cmux.")
	fmt.Fprintln(&out)
	for _, topic := range helpTopics {
		fmt.Fprintln(&out, topic.usageLine())
	}
	fmt.Fprintln(&out, "\nUse -h or --help after a command to see its flags and defaults.")
	fmt.Fprintf(&out, "Start and send check readiness for up to %d seconds and return after delivery.\n", readinessTimeout/time.Second)
	fmt.Fprintln(&out)
	out.WriteString(exitHelp)
	return out.String()
}

// Direct help can omit positionals. Once flag parsing starts, the flag set
// distinguishes a help request from a flag value that happens to be "-h".
func directHelp(args []string) (helpTopic, bool) {
	for _, topic := range helpTopics {
		prefix := strings.Fields(topic.name)
		if len(args) <= len(prefix) || strings.Join(args[:len(prefix)], " ") != topic.name {
			continue
		}
		for i, arg := range args[len(prefix):] {
			if i > len(strings.Fields(topic.positionals)) {
				break
			}
			if arg == "-h" || arg == "--help" {
				return topic, true
			}
			if !positional(arg) {
				break
			}
		}
	}
	return helpTopic{}, false
}

type flagHelp struct{ *flag.FlagSet }

func (flagHelp) Error() string { return flag.ErrHelp.Error() }

func (topic helpTopic) writeHelp(out io.Writer, set *flag.FlagSet) {
	fmt.Fprintln(out, topic.usageLine())
	fmt.Fprintln(out, topic.description)
	if set == nil || !topic.hasFlags {
		return
	}
	fmt.Fprintln(out, "\nFlags")
	set.VisitAll(func(option *flag.Flag) {
		name, description := flag.UnquoteUsage(option)
		if name != "" {
			name = " " + name
		}
		defaultValue := option.DefValue
		if getter, ok := option.Value.(flag.Getter); ok {
			if _, ok := getter.Get().(string); ok {
				defaultValue = strconv.Quote(defaultValue)
			}
		}
		fmt.Fprintf(out, "  -%s%s  %s (default %s)\n", option.Name, name, description, defaultValue)
	})
}

func main() {
	os.Exit(execute(os.Args[1:], os.Stdout, os.Stderr, systemTerminal))
}

// resultError is a failure that still has a result for stdout.
type resultError struct {
	error
	value any
	code  int
}

type runStatus struct {
	*runs.Run
	Objectives             *[]runs.ObjectiveStatus `json:"objectives,omitempty"`
	ObjectivesError        string                  `json:"objectives_error,omitempty"`
	objectivesErrorBounded bool
}

type doctorResult struct {
	Transport string          `json:"transport"`
	Available map[string]bool `json:"available"`
	*profile.CheckResult
}

func execute(args []string, stdout, stderr io.Writer, terminal terminalAPI) int {
	return executeWithInput(args, os.Stdin, stdout, stderr, terminal)
}

func executeWithInput(args []string, stdin io.Reader, stdout, stderr io.Writer, terminal terminalAPI) int {
	c := cli{terminal: terminal}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(stdout, usage())
		return 0
	}
	if topic, ok := directHelp(args); ok {
		var err error
		if topic.hasFlags {
			helpArgs := []string{"-h"}
			switch topic.name {
			case "doctor":
				_, err = c.command([]string{"doctor", "-h"})
			case "profiles list":
				_, err = profilesList(helpArgs)
			case "profiles route":
				_, err = profilesRoute(helpArgs)
			case "run create":
				_, err = createRun("", helpArgs)
			case "run events", "run wait":
				_, err = c.runEvents(strings.TrimPrefix(topic.name, "run "), "", helpArgs)
			case "result":
				_, err = attemptResult("", "", helpArgs)
			case "command run", "command accept", "command recover":
				_, err = nativeCommand(strings.TrimPrefix(topic.name, "command "), "", "", helpArgs)
			default:
				_, err = c.worker(strings.TrimPrefix(topic.name, "worker "), "", "", helpArgs)
			}
			var help flagHelp
			if !errors.As(err, &help) {
				fmt.Fprintln(stderr, err)
				return 1
			}
			topic.writeHelp(stdout, help.FlagSet)
		} else {
			topic.writeHelp(stdout, nil)
		}
		return 0
	}
	if len(args) > 0 && args[0] == "turn" {
		if err := receiveTurn(args[1:], stdin); err != nil {
			diagnostic, ok := runs.PublicLedgerLoadError(err)
			if !ok {
				if errors.Is(err, runs.ErrLedgerLoad) {
					diagnostic = "[redacted: incomplete session lookup]"
				} else {
					diagnostic = err.Error()
				}
			}
			fmt.Fprintln(stderr, "cannot store turn:", strings.Join(strings.Fields(diagnostic), " "))
		}
		return 0
	}
	value, err := c.command(args)
	var help flagHelp
	if errors.As(err, &help) {
		for _, topic := range helpTopics {
			if topic.name == help.Name() {
				topic.writeHelp(stdout, help.FlagSet)
				return 0
			}
		}
	}
	code := 1
	var result resultError
	if errors.As(err, &result) {
		value, code = result.value, result.code
	}
	var private map[string]bool
	var lookupErr error
	if runID := sessionOutputRun(args); positional(runID) {
		private, lookupErr = runs.PrivateSessionIDs(runID)
	} else if runID == "" && outputHasGuidance(value) {
		private, lookupErr = runs.AllPrivateSessionIDs()
	}
	if err == nil || result.value != nil {
		err = errors.Join(err, json.NewEncoder(stdout).Encode(redactSessionOutput(value, private, lookupErr)))
	}
	if err != nil {
		diagnostic, ok := runs.PublicLedgerLoadError(err)
		if ok {
			diagnostic = privateSessionRedactor(private).Replace(diagnostic)
		} else {
			diagnostic = sessionOutputRedactor(private, lookupErr)(err.Error())
		}
		fmt.Fprintln(stderr, diagnostic)
		return code
	}
	return 0
}

type cli struct {
	terminal terminalAPI
}

func (c cli) command(args []string) (any, error) {
	if len(args) == 0 {
		return nil, errors.New("missing command, see koryphos help")
	}
	switch args[0] {
	case "help":
		if len(args) == 1 {
			return struct {
				Usage string `json:"usage"`
			}{usage()}, nil
		}
	case "version", "--version":
		if len(args) == 1 {
			return struct {
				Version string `json:"version"`
			}{version}, nil
		}
	case "doctor":
		set := flags("doctor")
		name := set.String("profile", "", "worker profile to check. Without -engineering, omit -profile to check the local connection and available tools. With -engineering, -profile \"\" resolves the default profile and skips transport checks.")
		engineering := set.Bool("engineering", false, "report read-only engineering setup evidence, optionally scoped by -profile")
		if err := parse(set, args[1:]); err != nil {
			return nil, err
		}
		var profileSelected bool
		set.Visit(func(option *flag.Flag) { profileSelected = profileSelected || option.Name == "profile" })
		if *engineering {
			if profileSelected {
				return checkProfileEngineering(*name)
			}
			return checkEngineering(), nil
		}
		evidence, transportErr := c.terminal.doctor()
		available := map[string]bool{}
		for _, name := range []string{"git", "codex", "claude", "opencode", "opencode-native", "antigravity"} {
			_, lookupErr := profile.Executable(name)
			available[name] = lookupErr == nil
		}
		result := doctorResult{Transport: evidence, Available: available}
		if !profileSelected {
			return result, transportErr
		}
		root, err := gitRoot(".")
		if err != nil {
			return nil, err
		}
		check, err := profile.CheckProfile(context.Background(), root, *name)
		if err != nil {
			return nil, err
		}
		result.CheckResult = &check
		for _, item := range check.Checks {
			if item.Status == "failed" {
				return nil, resultError{errors.Join(errors.New("profile check failed"), transportErr), result, 1}
			}
		}
		if transportErr != nil {
			return nil, resultError{transportErr, result, 1}
		}
		return result, nil
	case "init":
		if len(args) == 1 {
			root, err := gitRoot(".")
			if err != nil {
				return nil, err
			}
			return initProject(root)
		}
	case "profiles":
		if len(args) >= 2 {
			switch args[1] {
			case "list":
				return profilesList(args[2:])
			case "route":
				return profilesRoute(args[2:])
			}
		}
	case "skill":
		if len(args) == 3 && args[1] == "install" && positional(args[2]) {
			return pathResult{args[2]}, installSkill(args[2])
		}
	case "run":
		if len(args) >= 3 && positional(args[2]) {
			switch args[1] {
			case "create":
				return createRun(args[2], args[3:])
			case "events", "wait":
				return c.runEvents(args[1], args[2], args[3:])
			}
		}
	case "status", "resume":
		if len(args) == 2 && positional(args[1]) {
			if args[0] == "resume" {
				return c.checkRoutedExits(args[1]).resume(args[1])
			}
			run, err := runs.Load(args[1])
			if err != nil {
				return nil, err
			}
			objectives, err := run.Objectives()
			result := runStatus{Run: run}
			if err != nil {
				if pub, ok := runs.PublicLedgerLoadError(err); ok {
					result.ObjectivesError, result.objectivesErrorBounded = pub, true
				} else {
					result.ObjectivesError = err.Error()
				}
			} else {
				result.Objectives = &objectives
			}
			return result, nil
		}
	case "analytics":
		if len(args) == 2 && positional(args[1]) {
			run, err := runs.Load(args[1])
			if err != nil {
				return nil, err
			}
			return run.Analytics(), nil
		}
	case "result":
		if len(args) >= 3 && positional(args[1]) && positional(args[2]) {
			return attemptResult(args[1], args[2], args[3:])
		}
	case "command":
		if len(args) >= 4 && positional(args[2]) && positional(args[3]) {
			return nativeCommand(args[1], args[2], args[3], args[4:])
		}
	case "worker":
		if len(args) >= 4 && positional(args[2]) && positional(args[3]) {
			return c.checkRoutedExits(args[2]).worker(args[1], args[2], args[3], args[4:])
		}
	}
	return nil, errors.New("invalid command or positionals, see koryphos help")
}

func profilesList(args []string) (any, error) {
	set := flags("profiles list")
	details := set.Bool("details", false, "show resolved settings, sources, and validation for each profile")
	tree := set.String("tree", ".", "worker Git worktree")
	if err := parse(set, args); err != nil {
		return nil, err
	}
	worktree, err := gitRoot(*tree)
	if err != nil {
		return nil, err
	}
	repo, err := gitCommon(worktree)
	if err != nil {
		return nil, err
	}
	root := routeProject(worktree, repo)
	if !*details {
		return profile.List(root)
	}
	return profile.InspectAll(root)
}

func positional(value string) bool {
	return value != "" && !strings.HasPrefix(value, "-")
}

func flags(name string) *flag.FlagSet {
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	return set
}

func afterFlag(set *flag.FlagSet, deps *[]string) {
	set.Func("after", "comma-separated accepted dependencies in this run", func(value string) error {
		if *deps != nil {
			return errors.New("-after may only be specified once")
		}
		ids := strings.Split(value, ",")
		for i, id := range ids {
			ids[i] = strings.TrimSpace(id)
			if ids[i] == "" {
				return errors.New("-after requires nonempty task IDs")
			}
		}
		*deps = ids
		return nil
	})
}

func parse(set *flag.FlagSet, args []string) error {
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return flagHelp{set}
		}
		return fmt.Errorf("%s: %w", set.Name(), err)
	}
	if set.NArg() != 0 {
		return fmt.Errorf("%s: unexpected argument %q", set.Name(), set.Arg(0))
	}
	return nil
}

func gitRoot(dir string) (string, error) {
	return gitPath(dir, "--show-toplevel")
}

func gitCommon(dir string) (string, error) {
	return gitPath(dir, "--path-format=absolute", "--git-common-dir")
}

func gitPath(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"rev-parse"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve Git path for %q: %w", dir, err)
	}
	path := strings.TrimSuffix(string(out), "\n")
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("invalid Git path for %q", dir)
	}
	return filepath.EvalSymlinks(path)
}

type pathResult struct {
	Path string `json:"path"`
}

func initProject(root string) (pathResult, error) {
	path := filepath.Join(root, ".koryphos.toml")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return pathResult{}, err
	}
	_, writeErr := io.WriteString(f, profile.Example)
	return pathResult{path}, errors.Join(writeErr, f.Close())
}

func createRun(id string, args []string) (*runs.Run, error) {
	set := flags("run create")
	limit := set.Int("limit", 0, "maximum concurrent workers (when omitted, use the default profile concurrency)")
	if err := parse(set, args); err != nil {
		return nil, err
	}
	root, err := gitRoot(".")
	if err != nil {
		return nil, err
	}
	if set.NFlag() == 0 {
		concurrency, err := profile.DefaultConcurrency(root)
		if err != nil {
			return nil, err
		}
		*limit = concurrency
	}
	if *limit < 1 {
		return nil, errors.New("run limit must be positive")
	}
	return runs.Create(id, root, *limit)
}
