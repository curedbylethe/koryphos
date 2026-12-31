// Package transport operates local interactive workers through cmux Nightly.
package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	bundledCLI   = "/Applications/cmux NIGHTLY.app/Contents/Resources/bin/cmux"
	queryTimeout = 5 * time.Second
)

// Terminal identifies a worker and carries its last observed status and reply.
type Terminal struct {
	Harness   string `json:"harness,omitempty"`
	ID        string `json:"id"`
	Tab       string `json:"tab"`
	Pane      string `json:"pane"`
	Workspace string `json:"workspace"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	Kind      string `json:"kind,omitempty"`
	State     string `json:"state,omitempty"`
	Sequence  string `json:"updated_seq,omitempty"`
	Reply     string `json:"reply"`
	Exit      *int   `json:"exit,omitempty"`
}

type cli string

// ErrExecutable marks an invalid cmux configuration or an unusable binary.
var ErrExecutable = errors.New("cmux executable unavailable")

// ErrProtocol marks a response that is incompatible with the cmux JSON protocol.
var ErrProtocol = errors.New("incompatible cmux response")

func nightly() (cli, error) {
	path := os.Getenv("CMUX_TUI_CLI")
	if path == "" {
		path = bundledCLI
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: CMUX_TUI_CLI must point to an absolute executable path", ErrExecutable)
	}
	if _, err := exec.LookPath(path); err != nil {
		return "", fmt.Errorf("%w: locate cmux Nightly: %w", ErrExecutable, err)
	}
	return cli(path), nil
}

// Doctor checks the configured binary and local terminal listing.
func Doctor() (string, error) {
	c, err := nightly()
	if err != nil {
		return "", err
	}
	out, err := c.run(queryTimeout, "", "--version")
	if err != nil {
		return "", fmt.Errorf("check cmux version: %w", err)
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		return "", errors.New("cmux version is empty")
	}
	var rows []agentRow
	if err := c.readJSON(&rows, "terminal", "list", "--agents"); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s (%s)", c, version), nil
}

var (
	workerName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	paneID     = regexp.MustCompile(`^pane_[[:alnum:]_-]+$`)
	terminalID = regexp.MustCompile(`^term_[[:alnum:]_-]+$`)
)

// cmuxHarness maps a Koryphos harness to the name cmux knows. OpenCode
// Native reports as OpenCode there; the true harness stays in run records.
func cmuxHarness(harness string) string {
	if harness == "opencode-native" {
		return "opencode"
	}
	return harness
}

func harnessMatches(reported, want string) bool {
	return reported == cmuxHarness(want)
}

// Start launches a worker and returns its identity before it is ready.
func Start(name, pane, placement, dir, harness string, argv []string) (Terminal, error) {
	t := Terminal{Name: name, Status: "starting"}
	if pane == "current" {
		c, err := nightly()
		if err != nil {
			return t, err
		}
		var current struct{ ID string }
		if err := c.readJSON(&current, "pane", "current", "show"); err != nil {
			return t, err
		}
		pane = current.ID
	}
	if !workerName.MatchString(name) || !paneID.MatchString(pane) {
		return t, errors.New("start requires a valid worker name and an explicit local pane ID")
	}
	if !slices.Contains([]string{"codex", "claude", "opencode", "opencode-native", "antigravity"}, harness) || len(argv) == 0 || !filepath.IsAbs(argv[0]) || !filepath.IsAbs(dir) {
		return t, errors.New("start requires a supported harness and absolute executable and working directory paths")
	}
	args := []string{"agent", "start", name, "--pane", pane}
	switch placement {
	case "", "tab":
	case "right", "down":
		args = append(args, "--split", placement)
	default:
		return t, fmt.Errorf("unsupported cmux placement %q", placement)
	}
	args = append(args, "--cwd", dir, "--no-focus", "--cmd", argv[0],
		"--harness", cmuxHarness(harness), "--no-wait", "--")
	args = append(args, argv[1:]...)
	c, err := nightly()
	if err != nil {
		return t, err
	}
	out, runErr := c.json(queryTimeout, "", args...)
	var launch launchRecord
	if err := json.Unmarshal(out, &launch); err != nil {
		if runErr != nil {
			return t, fmt.Errorf("cmux start has no confirmed terminal identity: %w", runErr)
		}
		return t, fmt.Errorf("decode cmux start: %w", err)
	}
	t, err = launch.terminal(name)
	if err != nil {
		if runErr != nil {
			return t, fmt.Errorf("cmux start has no confirmed terminal identity: %w", runErr)
		}
		return t, err
	}
	t.Harness = harness
	if placement == "" || placement == "tab" {
		if t.Pane != pane {
			return Terminal{Name: name, Status: "starting"}, errors.New("cmux start returned a different pane for tab placement")
		}
	}
	switch {
	case commandExit(runErr, 4) || (runErr == nil && launch.state() == "blocked"):
		t.Status, t.Kind = "blocked", launch.dialogKind()
		return t, nil
	case launch.state() == "exited" && (runErr == nil || commandExit(runErr, 1)):
		t.Status = "exited"
		return t, nil
	case runErr != nil:
		return t, fmt.Errorf("cmux start outcome is uncertain: %w", runErr)
	}
	return t, nil
}

type launchRecord struct {
	Terminal    string          `json:"terminal"`
	TerminalID  string          `json:"terminal_id"`
	Tab         string          `json:"tab"`
	TabID       string          `json:"tab_id"`
	Pane        string          `json:"pane"`
	PaneID      string          `json:"pane_id"`
	Workspace   string          `json:"workspace"`
	WorkspaceID string          `json:"workspace_id"`
	Name        string          `json:"name"`
	State       string          `json:"state"`
	Status      string          `json:"status"`
	Reason      string          `json:"reason"`
	ExitStatus  *int            `json:"exit_status"`
	Kind        string          `json:"kind"`
	Dialog      json.RawMessage `json:"dialog"`
}

func (r launchRecord) dialogKind() string {
	var dialog programStatus
	if json.Unmarshal(r.Dialog, &dialog) == nil {
		return first(dialog.ID, first(dialog.Kind, first(r.Kind, "dialog")))
	}
	var kind string
	_ = json.Unmarshal(r.Dialog, &kind)
	return first(kind, first(r.Kind, "dialog"))
}

func (r launchRecord) terminal(name string) (Terminal, error) {
	t := Terminal{Name: name, Status: "starting"}
	if (r.Name != "" && r.Name != name) ||
		conflict(r.Terminal, r.TerminalID) || conflict(r.Tab, r.TabID) ||
		conflict(r.Pane, r.PaneID) || conflict(r.Workspace, r.WorkspaceID) {
		return t, errors.New("cmux start returned conflicting terminal identity")
	}
	t.ID = first(r.Terminal, r.TerminalID)
	t.Tab = first(r.Tab, r.TabID)
	t.Pane = first(r.Pane, r.PaneID)
	t.Workspace = first(r.Workspace, r.WorkspaceID)
	t.Reply = r.Reason
	t.Exit = r.ExitStatus
	if err := t.validate(); err != nil {
		return Terminal{Name: name, Status: "starting"}, err
	}
	return t, nil
}

func (r launchRecord) state() string {
	return first(r.State, r.Status)
}

func conflict(a, b string) bool {
	return a != "" && b != "" && a != b
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (t Terminal) validate() error {
	if !terminalID.MatchString(t.ID) || t.Tab == "" || !paneID.MatchString(t.Pane) ||
		t.Workspace == "" || !workerName.MatchString(t.Name) {
		return errors.New("cmux terminal identity requires an ID, tab, pane, workspace and worker name")
	}
	return nil
}

type agentRow struct {
	Terminal  string `json:"terminal"`
	Tab       string `json:"tab_id"`
	Pane      string `json:"pane_id"`
	Workspace string `json:"workspace_id"`
	Name      string `json:"name"`
	Harness   string `json:"harness"`
	Status    string `json:"status"`
	Reply     string `json:"last_reply"`
}

type terminalRecord struct {
	ID         string   `json:"id"`
	Tab        string   `json:"tab_id"`
	Tabs       []string `json:"tab_ids"`
	Cwd        string   `json:"cwd"`
	Running    *bool    `json:"running"`
	Lifecycle  string   `json:"lifecycle"`
	ExitStatus *int     `json:"exit_status"`
	Exit       struct {
		Outcome struct {
			Code *int `json:"code"`
		} `json:"outcome"`
	} `json:"exit"`
}

// FindWorker recovers a live worker's identity from the agent list and terminal details.
func FindWorker(name, dir, harness string) (Terminal, error) {
	c, err := nightly()
	if err != nil {
		return Terminal{}, err
	}
	var rows []agentRow
	if err := c.readJSON(&rows, "terminal", "list", "--agents"); err != nil {
		return Terminal{}, err
	}
	var match Terminal
	for _, row := range rows {
		if row.Name != name || !harnessMatches(row.Harness, harness) || row.Status == "ended" {
			continue
		}
		t := Terminal{
			ID: row.Terminal, Tab: row.Tab, Pane: row.Pane, Workspace: row.Workspace,
			Name: row.Name, Harness: harness, Status: "starting",
		}
		if err := t.validate(); err != nil {
			return Terminal{}, err
		}
		var details terminalRecord
		if err := c.readJSON(&details, "terminal", t.ID, "show"); err != nil {
			return Terminal{}, err
		}
		if !details.matches(t) || details.Running == nil {
			return Terminal{}, fmt.Errorf("%w: incomplete cmux show record for %q", ErrIdentity, t.ID)
		}
		if !*details.Running || details.Lifecycle == "ended" || details.Lifecycle == "exited" {
			continue
		}
		if !filepath.IsAbs(details.Cwd) {
			return Terminal{}, fmt.Errorf("cmux show record has no absolute working directory for %q", t.ID)
		}
		if details.Cwd != dir {
			cwd, cwdErr := os.Stat(details.Cwd)
			want, wantErr := os.Stat(dir)
			if cwdErr != nil || wantErr != nil || !cwd.IsDir() || !os.SameFile(cwd, want) {
				continue
			}
		}
		if match.ID != "" {
			return Terminal{}, fmt.Errorf("multiple matching terminals for worker %q", name)
		}
		match = t
	}
	if match.ID == "" {
		return Terminal{}, fmt.Errorf("no matching terminal for worker %q", name)
	}
	return match, nil
}

func (r terminalRecord) matches(t Terminal) bool {
	return r.ID == t.ID && (r.Tab == t.Tab || slices.Contains(r.Tabs, t.Tab))
}

// Inspect reconciles the stored identity with the current agent list and terminal record.
func Inspect(t Terminal, pending bool) (Terminal, error) {
	return InspectContext(context.Background(), t, pending)
}

// InspectContext shares the caller's budget across all identity and status queries.
func InspectContext(ctx context.Context, t Terminal, pending bool) (Terminal, error) {
	c, err := nightly()
	if err != nil {
		t.Status = "unknown"
		return t, err
	}
	return c.inspectContext(ctx, t, pending)
}

// ErrIdentity marks an identity failure that polling cannot safely retry.
var ErrIdentity = errors.New("terminal identity could not be verified")

// ErrTerminalMissing means the terminal is missing or its tab has closed.
var ErrTerminalMissing = errors.New("terminal not found")

type programStatus struct {
	App      string `json:"app"`
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
	Status   string `json:"status"`
	Sequence string `json:"updated_seq"`
}

func (c cli) inspectContext(ctx context.Context, t Terminal, pending bool) (Terminal, error) {
	t.Status, t.Kind, t.State, t.Sequence = "unknown", "", "", ""
	if err := t.validate(); err != nil {
		return t, errors.Join(ErrIdentity, err)
	}
	var record *terminalRecord
	if err := c.readJSONContext(ctx, &record, "terminal", t.ID, "show"); err != nil {
		var exit *exec.ExitError
		if errors.Is(err, ErrIdentity) && errors.As(err, &exit) && exit.Exited() {
			err = fmt.Errorf("%w: %w", ErrTerminalMissing, err)
		}
		return t, err
	}
	if record == nil {
		return t, fmt.Errorf("%w: null cmux show record for %q", ErrProtocol, t.ID)
	}
	// cmux can retain the terminal record after closing its last tab.
	if record.ID == t.ID && record.Tab == "" && record.Tabs != nil && len(record.Tabs) == 0 {
		return t, fmt.Errorf("%w: %w: tab was closed for %q", ErrIdentity, ErrTerminalMissing, t.ID)
	}
	if !record.matches(t) {
		return t, fmt.Errorf("%w: mismatched cmux show record for %q", ErrIdentity, t.ID)
	}
	harness := first(t.Harness, "codex")
	var rows []agentRow
	if err := c.readJSONContext(ctx, &rows, "terminal", "list", "--agents"); err != nil {
		return t, err
	}
	var row *agentRow
	for i := range rows {
		if rows[i].Terminal != t.ID && rows[i].Tab != t.Tab {
			continue
		}
		if row != nil {
			return t, fmt.Errorf("%w: ambiguous cmux terminal %q", ErrIdentity, t.ID)
		}
		row = &rows[i]
	}
	if row != nil && (row.Terminal != t.ID || row.Tab != t.Tab || row.Pane != t.Pane ||
		row.Workspace != t.Workspace || !harnessMatches(row.Harness, harness) || row.Name != t.Name && !(pending && row.Name == "")) {
		return t, fmt.Errorf("%w: no exact agent identity for cmux terminal %q", ErrIdentity, t.ID)
	}
	if row != nil {
		t.Reply = row.Reply
	}
	if record.Running != nil && !*record.Running || record.Lifecycle == "ended" || record.Lifecycle == "exited" || row != nil && row.Status == "ended" {
		t.Status = "exited"
		if record.ExitStatus != nil {
			t.Exit = record.ExitStatus
		} else if record.Exit.Outcome.Code != nil {
			t.Exit = record.Exit.Outcome.Code
		}
		return t, nil
	}
	// cmux can drop an exited agent row while retaining the terminal record.
	if row == nil && !pending {
		return t, fmt.Errorf("%w: no exact agent identity for cmux terminal %q", ErrIdentity, t.ID)
	}
	if record.Running == nil {
		return t, fmt.Errorf("%w: cmux show record has no running state for %q", ErrProtocol, t.ID)
	}
	t.Exit = record.ExitStatus
	// A newly launched worker can exist before cmux registers its agent row.
	if row == nil || row.Name == "" {
		t.Status = "starting"
		return t, nil
	}

	var records []programStatus
	if err := c.readJSONContext(ctx, &records, "terminal", t.ID, "status"); err != nil {
		return t, err
	}
	app := cmuxHarness(harness)
	if harness == "claude" {
		app = "claude-code"
	}
	t.Status = "starting"
	var blocked, question string
	for _, record := range records {
		if record.App != app {
			continue
		}
		if record.State == "blocked" && blocked == "" {
			blocked = first(record.ID, first(record.Kind, "dialog"))
		}
		if record.ID != "" {
			continue
		}
		t.State, t.Sequence = record.State, record.Sequence
		switch record.State {
		case "idle", "done", "error":
			t.Status = "idle"
		case "working":
			t.Status = "working"
			// A question can leave the root working while cmux flags the dialog.
			if record.Status == "blocked" {
				question = "question"
			}
		case "blocked":
			t.Status = "blocked"
		default:
			t.Status = "unknown"
		}
		if _, err := strconv.ParseUint(t.Sequence, 10, 64); err != nil {
			t.Status = "unknown"
		}
	}
	if kind := first(blocked, question); kind != "" {
		t.Status, t.Kind = "blocked", kind
	}
	return t, nil
}

// ErrNotSent means cmux explicitly refused to submit the brief.
var ErrNotSent = errors.New("brief not sent")

// Send submits once using the caller's verified readiness observation.
func Send(t Terminal, text string, timeout time.Duration) (Terminal, error) {
	if err := t.validate(); err != nil {
		return t, err
	}
	if t.Status != "idle" || timeout <= 0 {
		return t, errors.New("send requires a ready terminal and time remaining")
	}
	c, err := nightly()
	if err != nil {
		return t, err
	}
	out, runErr := c.run(timeout, text, "--json", "terminal", t.ID, "send", "--text", "-", "--wait", "none")
	var receipt struct {
		Terminal, Wait string
		Sent           bool
	}
	decodeErr := json.Unmarshal(out, &receipt)
	if runErr != nil {
		var exit *exec.ExitError
		if errors.As(runErr, &exit) && exit.ExitCode() > 0 && exit.ExitCode() != 124 && !receipt.Sent &&
			hasErrorCode(out, runErr, "agent.waiting_for_input") {
			return t, fmt.Errorf("%w: %w", ErrNotSent, runErr)
		}
		t.Status = "unknown"
		return t, fmt.Errorf("cmux send to %q: %w", t.ID, runErr)
	}
	if decodeErr != nil || !receipt.Sent || receipt.Terminal != t.ID || receipt.Wait != "none" {
		t.Status = "unknown"
		return t, errors.New("cmux did not confirm submission to the expected terminal")
	}
	return t, nil
}

// Read returns the screen text using the caller's verified terminal identity.
func Read(t Terminal) (string, error) {
	if err := t.validate(); err != nil {
		return "", err
	}
	c, err := nightly()
	if err != nil {
		return "", err
	}
	var screen struct {
		Text *string `json:"text"`
	}
	if err := c.readJSON(&screen, "terminal", t.ID, "screen", "read"); err != nil {
		return "", err
	}
	if screen.Text == nil {
		return "", errors.New("cmux screen response has no text field")
	}
	return *screen.Text, nil
}

func (c cli) readJSON(dst any, args ...string) error {
	return c.readJSONContext(context.Background(), dst, args...)
}

func (c cli) readJSONContext(ctx context.Context, dst any, args ...string) error {
	out, err := c.runContext(ctx, 2*queryTimeout, "", append([]string{"--json"}, args...)...)
	if err != nil {
		if args[0] == "terminal" && terminalID.MatchString(args[1]) &&
			(hasErrorCode(out, err, "selector.not_found") || hasErrorCode(out, err, "resource.not_found")) {
			err = fmt.Errorf("%w: %w", ErrIdentity, err)
		}
		return fmt.Errorf("cmux %s: %w", strings.Join(args, " "), err)
	}
	if err := json.Unmarshal(out, dst); err != nil {
		return fmt.Errorf("%w: decode cmux %s: %w", ErrProtocol, strings.Join(args, " "), err)
	}
	return nil
}

func (c cli) json(timeout time.Duration, input string, args ...string) ([]byte, error) {
	return c.run(timeout+queryTimeout, input, append([]string{"--json"}, args...)...)
}

type cliError struct {
	cause      error
	diagnostic string
}

func (e *cliError) Error() string {
	if e.diagnostic == "" {
		return e.cause.Error()
	}
	return e.cause.Error() + ": " + e.diagnostic
}

func (e *cliError) Unwrap() error { return e.cause }

func (c cli) run(timeout time.Duration, input string, args ...string) ([]byte, error) {
	return c.runContext(context.Background(), timeout, input, args...)
}

func (c cli) runContext(parent context.Context, timeout time.Duration, input string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, string(c), args...)
	cmd.WaitDelay = time.Second
	if parent.Done() != nil {
		cmd.WaitDelay = 20 * time.Millisecond
	}
	cmd.Stdin = strings.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.ENOEXEC) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		err = fmt.Errorf("%w: %w", ErrExecutable, err)
	}
	diagnostic := strings.TrimSpace(stderr.String())
	if diagnostic == "" {
		var response struct{ Code, Message string }
		if json.Unmarshal(out, &response) == nil {
			if code := strings.Join(strings.Fields(response.Code), " "); code != "" {
				diagnostic = fmt.Sprintf("%.128s", code)
				if message := strings.Join(strings.Fields(response.Message), " "); message != "" {
					diagnostic += fmt.Sprintf(": %.512s", message)
				}
			}
		}
	}
	return out, &cliError{cause: err, diagnostic: diagnostic}
}

func commandExit(err error, code int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == code
}

func hasErrorCode(out []byte, err error, code string) bool {
	var response struct{ Code string }
	var failure *cliError
	if len(bytes.TrimSpace(out)) == 0 && errors.As(err, &failure) {
		out = []byte(failure.diagnostic)
	}
	return json.Unmarshal(out, &response) == nil && response.Code == code
}
