package transport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	id        = "term_0123456789abcdef0123456789abcdef"
	tab       = "tab_0123456789abcdef0123456789abcdef"
	pane      = "pane_0123456789abcdef0123456789abcdef"
	workspace = "ws_0123456789abcdef0123456789abcdef"
	name      = "test-worker"
)

type fakeStep struct {
	Args   []string `json:"args"`
	Stdin  string   `json:"stdin"`
	Stdout string   `json:"stdout"`
	Stderr string   `json:"stderr"`
	Exit   int      `json:"exit"`
}

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "fake cmux" {
		code, err := runFakeStep()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 125
		}
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func runFakeStep() (int, error) {
	dir := os.Getenv("KORYPHOS_TEST_TRANSPORT")
	data, err := os.ReadFile(filepath.Join(dir, "steps.json"))
	if err != nil {
		return 0, err
	}
	var steps []fakeStep
	if err := json.Unmarshal(data, &steps); err != nil {
		return 0, err
	}
	position := filepath.Join(dir, "position")
	data, err = os.ReadFile(position)
	if err != nil {
		return 0, err
	}
	index, err := strconv.Atoi(string(data))
	if err != nil {
		return 0, err
	}
	if err := os.WriteFile(position, []byte(strconv.Itoa(index+1)), 0600); err != nil {
		return 0, err
	}
	if index >= len(steps) {
		return 0, fmt.Errorf("unexpected cmux call %q", os.Args[1:])
	}
	step := steps[index]
	if !slices.Equal(os.Args[1:], step.Args) {
		return 0, fmt.Errorf("cmux args %q, want %q", os.Args[1:], step.Args)
	}
	stdin, err := io.ReadAll(os.Stdin)
	if err != nil {
		return 0, err
	}
	if string(stdin) != step.Stdin {
		return 0, fmt.Errorf("cmux stdin %q, want %q", stdin, step.Stdin)
	}
	fmt.Fprint(os.Stdout, step.Stdout)
	fmt.Fprint(os.Stderr, step.Stderr)
	return step.Exit, nil
}

func useFake(t *testing.T, steps ...fakeStep) string {
	t.Helper()
	dir := t.TempDir()
	body, err := json.Marshal(steps)
	if err != nil {
		t.Fatal(err)
	}
	position := filepath.Join(dir, "position")
	for path, content := range map[string][]byte{
		position:                         []byte("0"),
		filepath.Join(dir, "steps.json"): body,
	} {
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fake cmux")
	if err := os.Symlink(self, path); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CMUX_TUI_CLI", path)
	// The fake is itself a race-instrumented subprocess.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("KORYPHOS_TEST_TRANSPORT", dir)
	t.Cleanup(func() {
		got, err := os.ReadFile(position)
		if err != nil || string(got) != strconv.Itoa(len(steps)) {
			t.Errorf("fake cmux calls = %q, %v, want %d", got, err, len(steps))
		}
	})
	return path
}

func worker() Terminal {
	return Terminal{ID: id, Tab: tab, Pane: pane, Workspace: workspace, Name: name, Status: "idle", State: "idle", Sequence: "1"}
}

func listRow(status string) string {
	return fmt.Sprintf(`{"terminal":%q,"tab_id":%q,"pane_id":%q,"workspace_id":%q,"name":%q,"harness":"codex","status":%q,"last_reply":"latest"}`,
		id, tab, pane, workspace, name, status)
}

func list(rows string) fakeStep {
	return fakeStep{Args: []string{"--json", "terminal", "list", "--agents"}, Stdout: "[" + rows + "]"}
}

func show(running bool, lifecycle, exit string) fakeStep {
	return fakeStep{
		Args:   []string{"--json", "terminal", id, "show"},
		Stdout: fmt.Sprintf(`{"id":%q,"tab_id":%q,"running":%t,"lifecycle":%q%s}`, id, tab, running, lifecycle, exit),
	}
}

func startStep(dir, placement, state string, exit int, argv []string) fakeStep {
	args := []string{"--json", "agent", "start", name, "--pane", pane}
	if placement != "tab" {
		args = append(args, "--split", placement)
	}
	args = append(args, "--cwd", dir, "--no-focus", "--cmd", argv[0], "--harness", "codex", "--no-wait", "--")
	args = append(args, argv[1:]...)
	return fakeStep{Args: args, Exit: exit,
		Stdout: fmt.Sprintf(`{"terminal":%q,"tab_id":%q,"pane_id":%q,"workspace_id":%q,"state":%q}`, id, tab, pane, workspace, state)}
}

func TestDoctorUsesNightlyOverride(t *testing.T) {
	path := useFake(t, fakeStep{Args: []string{"--version"}, Stdout: "cmux 2.0.0\n"}, list(""))
	got, err := Doctor()
	if err != nil || got != path+" (cmux 2.0.0)" {
		t.Fatalf("Doctor = %q, %v", got, err)
	}
}

func TestStartReturnsIdentityWithoutWaiting(t *testing.T) {
	dir := t.TempDir()
	argv := []string{"/usr/bin/env", "CODEX_HOME=/tmp/a b", "/Applications/Codex Binary", "--literal", "$(do nothing)"}
	useFake(t, startStep(dir, "right", "started", 0, argv))
	got, err := Start(name, pane, "right", dir, "codex", argv)
	if err != nil || got.ID != id || got.Status != "starting" {
		t.Fatalf("Start = %+v, %v", got, err)
	}
}

func TestFindWorker(t *testing.T) {
	dir := t.TempDir()
	recordedDir := dir
	if runtime.GOOS == "darwin" {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		recordedDir = fmt.Sprintf("/.vol/%d/%d", uint32(stat.Dev), stat.Ino)
	}
	wrongDir := filepath.Join(dir, "nested")
	if err := os.Mkdir(wrongDir, 0700); err != nil {
		t.Fatal(err)
	}
	otherID := "term_second"
	row := listRow("idle")
	otherRow := strings.Replace(row, id, otherID, 1)
	details := func(terminal, cwd string, live bool) fakeStep {
		return fakeStep{
			Args:   []string{"--json", "terminal", terminal, "show"},
			Stdout: fmt.Sprintf(`{"id":%q,"tab_id":%q,"running":%t,"cwd":%q}`, terminal, tab, live, cwd),
		}
	}
	for _, tc := range []struct {
		name, reason string
		steps        []fakeStep
	}{
		{"one worktree match", "", []fakeStep{list(row), details(id, recordedDir, true)}},
		{"no agent rows", "no matching terminal", []fakeStep{list("")}},
		{"wrong name and harness", "no matching terminal", []fakeStep{list(
			strings.Replace(row, name, name+"-extra", 1) + "," + strings.Replace(row, "codex", "claude", 1))}},
		{"wrong folder", "no matching terminal", []fakeStep{list(row), details(id, wrongDir, true)}},
		{"same name in another folder", "", []fakeStep{list(otherRow + "," + row), details(otherID, wrongDir, true), details(id, dir, true)}},
		{"multiple matches", "multiple matching terminals", []fakeStep{list(row + "," + otherRow), details(id, dir, true), details(otherID, dir, true)}},
		{"missing folder evidence", "no absolute working directory", []fakeStep{list(row), details(id, "", true)}},
		{"exited terminal", "no matching terminal", []fakeStep{list(row), details(id, dir, false)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useFake(t, tc.steps...)
			got, err := FindWorker(name, dir, "codex")
			if tc.reason != "" {
				if err == nil || !strings.Contains(err.Error(), tc.reason) || got.ID != "" {
					t.Fatalf("FindWorker = %+v, %v, want %q", got, err, tc.reason)
				}
				return
			}
			want := Terminal{ID: id, Tab: tab, Pane: pane, Workspace: workspace, Name: name, Harness: "codex", Status: "starting"}
			if err != nil || got != want {
				t.Fatalf("FindWorker = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

func TestStartProvisionalOutcomes(t *testing.T) {
	for _, tc := range []struct {
		state  string
		exit   int
		status string
		kind   string
	}{
		{"ready", 0, "starting", ""},
		{"blocked", 4, "blocked", "startup/trust"},
		{"exited", 1, "exited", ""},
	} {
		t.Run(tc.state, func(t *testing.T) {
			dir := t.TempDir()
			argv := []string{"/usr/bin/env"}
			step := startStep(dir, "tab", tc.state, tc.exit, argv)
			if tc.kind != "" {
				step.Stdout = strings.TrimSuffix(step.Stdout, "}") + `,"dialog":{"id":"startup/trust","kind":"permission"}}`
			}
			useFake(t, step)
			got, err := Start(name, pane, "tab", dir, "codex", argv)
			if err != nil || got.ID != id || got.Status != tc.status || got.Kind != tc.kind {
				t.Fatalf("Start = %+v, %v; want %s and an identity", got, err, tc.status)
			}
		})
	}
}

func TestStartRejectsWrongPaneForTabPlacement(t *testing.T) {
	dir := t.TempDir()
	argv := []string{"/usr/bin/env"}
	step := startStep(dir, "tab", "ready", 0, argv)
	step.Stdout = strings.Replace(step.Stdout, pane, "pane_other", 1)
	useFake(t, step)
	got, err := Start(name, pane, "tab", dir, "codex", argv)
	if err == nil || got != (Terminal{Name: name, Status: "starting"}) {
		t.Fatalf("Start = %+v, %v; want a provisional result without terminal identity and a placement error", got, err)
	}
}

func TestStartReturnsSocketDiagnostic(t *testing.T) {
	dir := t.TempDir()
	argv := []string{filepath.Join(dir, "codex")}
	step := startStep(dir, "tab", "", 1, argv)
	step.Stdout = `{"code":"socket.unavailable","message":"connection refused"}`
	useFake(t, step)

	_, err := Start(name, pane, "tab", dir, "codex", argv)
	if err == nil || !strings.Contains(err.Error(), "socket.unavailable") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("Start error = %v, want cmux socket code and message", err)
	}
}

func TestStartRejectsIncompleteIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stdout string
	}{
		{
			name:   "missing fields",
			stdout: fmt.Sprintf(`{"terminal_id":%q,"pane_id":%q,"state":"ready"}`, id, pane),
		},
		{
			name:   "invalid terminal id",
			stdout: fmt.Sprintf(`{"terminal_id":"bad","tab_id":%q,"pane_id":%q,"workspace_id":%q,"state":"ready"}`, tab, pane, workspace),
		},
		{
			name:   "conflicting terminal id",
			stdout: fmt.Sprintf(`{"terminal":%q,"terminal_id":"term_other","tab_id":%q,"pane_id":%q,"workspace_id":%q,"state":"ready"}`, id, tab, pane, workspace),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			argv := []string{"/usr/bin/env"}
			step := startStep(dir, "tab", "ready", 0, argv)
			step.Stdout = tc.stdout
			useFake(t, step)
			got, err := Start(name, pane, "tab", dir, "codex", argv)
			if err == nil || !strings.Contains(err.Error(), "identity") || got != (Terminal{Name: name, Status: "starting"}) {
				t.Fatalf("Start = %+v, %v; want a provisional result without terminal identity and an identity error", got, err)
			}
		})
	}
}

func TestInspectRejectsIdentityDisagreement(t *testing.T) {
	row := listRow("idle")
	running := show(true, "running", "")
	wrongShow := running
	wrongShow.Stdout = strings.Replace(wrongShow.Stdout, tab, "tab_other", 1)
	for _, tc := range []struct {
		name  string
		steps []fakeStep
	}{
		{"missing", []fakeStep{running, list("")}},
		{"duplicate", []fakeStep{running, list(row + "," + row)}},
		{"other terminal on tab", []fakeStep{running, list(strings.Replace(row, id, "term_other", 1))}},
		{"moved workspace", []fakeStep{running, list(strings.Replace(row, workspace, "ws_other", 1))}},
		{"replaced pane", []fakeStep{running, list(strings.Replace(row, pane, "pane_other", 1))}},
		{"changed name", []fakeStep{running, list(strings.Replace(row, name, "other-worker", 1))}},
		{"wrong harness", []fakeStep{running, list(strings.Replace(row, "codex", "claude", 1))}},
		{"mismatched show", []fakeStep{wrongShow}},
		{"exited with mismatched row", []fakeStep{show(false, "exited", ""), list(strings.Replace(row, pane, "pane_other", 1))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useFake(t, tc.steps...)
			got, err := Inspect(worker(), false)
			if !errors.Is(err, ErrIdentity) || got.Status != "unknown" {
				t.Fatalf("Inspect = %+v, %v; want unknown and an error", got, err)
			}
		})
	}
}

func status(body string) fakeStep {
	return fakeStep{Args: []string{"--json", "terminal", id, "status"}, Stdout: body}
}

func TestInspectHarnessState(t *testing.T) {
	for _, tc := range []struct {
		name, row, records, state, sequence, status, kind string
	}{
		{"no root", "idle", `[{"app":"claude-code","state":"idle","updated_seq":"1"}]`, "", "", "starting", ""},
		{"delayed root", "working", `[{"app":"codex","state":"idle","status":"done","updated_seq":"6"},{"app":"claude-code","state":"blocked"}]`, "idle", "6", "idle", ""},
		{"trust", "idle", `[{"app":"codex","id":"startup/trust","kind":"permission","state":"blocked","updated_seq":"1"}]`, "", "", "blocked", "startup/trust"},
		{"hooks", "working", `[{"app":"codex","state":"idle","updated_seq":"5"},{"app":"codex","id":"startup/hooks","state":"blocked","updated_seq":"6"}]`, "idle", "5", "blocked", "startup/hooks"},
		{"permission", "done", `[{"app":"codex","state":"blocked","kind":"permission","updated_seq":"6"}]`, "blocked", "6", "blocked", "permission"},
		{"question", "working", `[{"app":"codex","state":"working","status":"blocked","updated_seq":"8"}]`, "working", "8", "blocked", "question"},
		{"failed turn", "working", `[{"app":"codex","state":"error","status":"working","updated_seq":"8"}]`, "error", "8", "idle", ""},
		{"interrupted", "done", `[{"app":"codex","state":"idle","status":"done","updated_seq":"8"}]`, "idle", "8", "idle", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useFake(t, show(true, "running", ""), list(listRow(tc.row)), status(tc.records))
			got, err := Inspect(worker(), false)
			if err != nil || got.Status != tc.status || got.Kind != tc.kind || got.State != tc.state || got.Sequence != tc.sequence {
				t.Fatalf("Inspect = %+v, %v", got, err)
			}
		})
	}
}

func TestInspectPendingAgentRegistration(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  string
	}{
		{"missing", ""},
		{"unnamed", strings.Replace(listRow("idle"), `"name":"test-worker"`, `"name":null`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useFake(t, show(true, "running", ""), list(tc.row),
				fakeStep{Args: []string{"--json", "terminal", id, "screen", "read"}, Stdout: `{"text":"Starting"}`},
				show(true, "running", ""), list(tc.row))
			got, err := Inspect(worker(), true)
			if err != nil || got.Status != "starting" {
				t.Fatalf("Inspect pending = %+v, %v", got, err)
			}
			if screen, err := Read(got); err != nil || screen != "Starting" {
				t.Fatalf("Read pending = %q, %v", screen, err)
			}
			if got, err := Inspect(worker(), false); !errors.Is(err, ErrIdentity) {
				t.Fatalf("Inspect submitted = %+v, %v", got, err)
			}
		})
	}
}

func TestInspectMissingSelector(t *testing.T) {
	fault := fakeStep{Exit: 1, Stderr: `{"code":"selector.not_found"}`, Args: []string{"--json", "terminal", id, "show"}}
	useFake(t, fault, show(true, "running", ""), list(listRow("idle")),
		fakeStep{Exit: 1, Stdout: `{"code":"resource.not_found"}`, Args: []string{"--json", "terminal", id, "status"}})
	for _, pending := range []bool{true, false} {
		if got, err := Inspect(worker(), pending); !errors.Is(err, ErrIdentity) ||
			errors.Is(err, ErrTerminalMissing) != pending || got.Status != "unknown" {
			t.Fatalf("Inspect = %+v, %v", got, err)
		}
	}
}

func TestInspectClosedTabAndAlternateTabs(t *testing.T) {
	for _, tc := range []struct {
		name, terminalID, tabFields string
		closed, attached            bool
	}{
		{"closed", id, `"tab_id":null,"tab_ids":[]`, true, false},
		{"different terminal", "term_other", `"tab_id":null,"tab_ids":[]`, false, false},
		{"incomplete record", id, `"tab_id":null`, false, false},
		{"other tab", id, `"tab_id":"tab_other","tab_ids":["tab_other"]`, false, false},
		{"other primary and recorded alternate", id, fmt.Sprintf(`"tab_id":"tab_other","tab_ids":["tab_other",%q]`, tab), false, true},
		{"recorded tab without primary", id, fmt.Sprintf(`"tab_id":null,"tab_ids":[%q]`, tab), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := []fakeStep{{
				Args:   []string{"--json", "terminal", id, "show"},
				Stdout: fmt.Sprintf(`{"id":%q,"running":true,"lifecycle":"running",%s}`, tc.terminalID, tc.tabFields),
			}}
			if tc.attached {
				steps = append(steps, list(listRow("idle")), status(`[{"app":"codex","state":"idle","updated_seq":"1"}]`))
			}
			useFake(t, steps...)
			got, err := Inspect(worker(), false)
			switch {
			case tc.attached:
				if err != nil || got.Status != "idle" || got.Tab != tab {
					t.Fatalf("Inspect = %+v, %v; want recorded tab at idle", got, err)
				}
			case tc.closed:
				if !errors.Is(err, ErrTerminalMissing) || got.Status != "unknown" || !strings.Contains(err.Error(), "tab was closed") {
					t.Fatalf("Inspect = %+v, %v; want closed tab", got, err)
				}
			default:
				if !errors.Is(err, ErrIdentity) || errors.Is(err, ErrTerminalMissing) || got.Status != "unknown" {
					t.Fatalf("Inspect = %+v, %v; want identity error", got, err)
				}
			}
		})
	}
}

func TestInspectRetainsExitZero(t *testing.T) {
	useFake(t, show(false, "exited", `,"exit_status":0,"exit":{"outcome":{"code":9}}`), list(listRow("ended")),
		show(false, "exited", ""), list(""))
	got, err := Inspect(worker(), false)
	if err != nil || got.Status != "exited" || got.Exit == nil || *got.Exit != 0 {
		t.Fatalf("Inspect = %+v, %v; want exited with exit 0", got, err)
	}
	got, err = Inspect(got, false)
	if err != nil || got.Status != "exited" || got.Exit == nil || *got.Exit != 0 {
		t.Fatalf("Inspect without exit_status = %+v, %v; want exited with retained exit 0", got, err)
	}
}

func TestReadRejectsMissingText(t *testing.T) {
	useFake(t, fakeStep{Args: []string{"--json", "terminal", id, "screen", "read"}, Stdout: "{}"})
	if _, err := Read(worker()); err == nil || !strings.Contains(err.Error(), "no text field") {
		t.Fatal("Read accepted a response without screen text")
	}
}

func TestHarnessIdentityAndStatusApp(t *testing.T) {
	for _, tc := range []struct {
		name, harness, app, wantStatus, wantState, wantSeq string
	}{
		{"Claude Code", "claude", "claude-code", "idle", "idle", "1"},
		{"OpenCode", "opencode", "opencode", "idle", "idle", "1"},
		{"OpenCode Native", "opencode-native", "opencode", "idle", "idle", "1"},
		{"Antigravity", "antigravity", "antigravity", "idle", "idle", "1"},
		{"Codex", "codex", "codex", "idle", "idle", "1"},
		{"Codex inside Claude", "claude", "codex", "starting", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			argv := []string{"/bin/" + tc.harness}
			start := startStep(dir, "tab", "ready", 0, argv)
			for i, arg := range start.Args {
				if arg == "codex" {
					start.Args[i] = cmuxHarness(tc.harness)
				}
			}
			useFake(t, start, show(true, "running", ""), list(strings.Replace(listRow("working"), "codex", cmuxHarness(tc.harness), 1)),
				status(fmt.Sprintf(`[{"app":%q,"id":"","kind":null,"state":"idle","status":"idle","updated_seq":"1"}]`, tc.app)))
			got, err := Start(name, pane, "tab", dir, tc.harness, argv)
			if err != nil || got.Status != "starting" || got.Harness != tc.harness {
				t.Fatalf("Start = %+v, %v", got, err)
			}
			got, err = Inspect(got, true)
			if err != nil || got.Status != tc.wantStatus || got.State != tc.wantState || got.Sequence != tc.wantSeq {
				t.Fatalf("Inspect = %+v, %v", got, err)
			}
		})
	}
}

func TestSendReceiptAndRefusals(t *testing.T) {
	const prompt = "first line\n$HOME, \"quotes\" and متن فارسی\n"
	for _, tc := range []struct {
		name, out, stderr string
		exit              int
		ok, retry         bool
	}{
		{"receipt", fmt.Sprintf(`{"sent":true,"terminal":%q,"wait":"none"}`, id), "", 0, true, false},
		{"wrong terminal", `{"sent":true,"terminal":"term_other","wait":"none"}`, "", 0, false, false},
		{"wrong wait", fmt.Sprintf(`{"sent":true,"terminal":%q,"wait":"idle"}`, id), "", 0, false, false},
		{"receipt and process error", fmt.Sprintf(`{"sent":true,"terminal":%q,"wait":"none"}`, id), "", 1, false, false},
		{"dialog", "", `{"code":"agent.waiting_for_input"}`, 1, false, true},
		{"not submitted", `{"code":"send.not_submitted"}`, "", 1, false, false},
		{"not submitted on stderr", "", `{"code":"send.not_submitted","sent":true,"terminal":"term_fixture"}`, 1, false, false},
		{"diagnostic only", `{"message":"agent.waiting_for_input"}`, "", 1, false, false},
		{"timeout", `{"code":"send.not_submitted"}`, "", 124, false, false},
		{"conflicting receipt", `{"sent":true,"terminal":"term_other","code":"send.not_submitted"}`, "", 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useFake(t, fakeStep{
				Args: []string{"--json", "terminal", id, "send", "--text", "-", "--wait", "none"}, Stdin: prompt,
				Stdout: tc.out, Stderr: tc.stderr, Exit: tc.exit,
			})
			got, err := Send(worker(), prompt, time.Second)
			if (err == nil) != tc.ok || errors.Is(err, ErrNotSent) != tc.retry ||
				(tc.ok && got != worker()) {
				t.Fatalf("Send = %+v, %v", got, err)
			}
		})
	}
}
