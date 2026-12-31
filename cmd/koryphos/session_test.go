package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/profile"
	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

const privateSession = "5a22389f-private-native-session"

func isolatedTestWorker(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
	return transport.Terminal{ID: name, Name: name, Status: "idle", State: "idle", Sequence: "1"}, nil
}

func sessionFixture(t *testing.T, sandbox string) testFixture {
	t.Helper()
	return sessionFixtureWithProfile(t, sandbox, "")
}

func sessionFixtureWithProfile(t *testing.T, sandbox, config string) testFixture {
	t.Helper()
	f := fixture(t, 4)
	if config != "" {
		writeProfileConfig(t, config)
	}
	home := filepath.Join(os.Getenv("HOME"), ".codex")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	for _, name := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
		t.Setenv(name, "")
	}
	f.terminal.start = isolatedTestWorker
	f.terminal.process = func(string) transport.ProcessIdentity {
		return transport.ProcessIdentity{PID: 42, StartTime: "fixture"}
	}
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
	f.terminal.inspect = sample{state: "done", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-sandbox", sandbox)
	deliverTurn(t, codexPayload(t, privateSession, "first", "completed implementation", "secret prompt"))
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	if task := mustTask(t, "task"); task.CheckpointRevision != f.revision || task.CheckpointUnverified {
		t.Fatalf("report checkpoint = %q, unverified=%t", task.CheckpointRevision, task.CheckpointUnverified)
	}
	if err := os.WriteFile(f.brief, []byte("new follow-up instruction\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSessionFlags(t *testing.T) {
	for _, test := range []struct {
		flags    sessionFlags
		replaces string
		want     string
	}{
		{sessionFlags{fresh: true, predecessor: "task"}, "", "mutually exclusive"},
		{sessionFlags{fresh: true, fallback: true}, "", "mutually exclusive"},
		{sessionFlags{fallback: true}, "", "requires"},
		{sessionFlags{predecessor: "other/task"}, "task", "same task"},
		{sessionFlags{predecessor: "bad/task/path"}, "", "[RUN/]TASK"},
	} {
		if _, err := test.flags.admission("run", test.replaces, "brief"); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("flags %+v error = %v, want %q", test.flags, err, test.want)
		}
	}
	flags := sessionFlags{predecessor: "task", fallback: true}
	got, err := flags.admission("run", "run/task", "brief")
	if err != nil || got.Predecessor != "run/task" {
		t.Fatalf("qualified predecessor = %+v, %v", got, err)
	}
}

func TestSessionResumeNewReceiverAndRedaction(t *testing.T) {
	f := sessionFixture(t, "read-only")
	deliverTurn(t, codexPayload(t, privateSession, "prior-"+privateSession, "prior response", "secret prompt"))
	deliverTurn(t, codexPayload(t, privateSession, "turn-"+privateSession, "completed "+privateSession, "secret prompt"))
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		task.Blocker = "diagnostic " + privateSession
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	results := [][]string{{"result", "run", "task"}, {"worker", "result", "run", "task"}}
	for _, output := range append(slices.Clone(results), []string{"status", "run"}) {
		code, out, stderr := invoke(f.terminal, output...)
		if code != 0 || stderr != "" || strings.Contains(out, privateSession) ||
			!strings.Contains(out, `"turn":"turn-[redacted session]"`) {
			t.Fatalf("receipt redaction %v = %d, %s, %q", output, code, out, stderr)
		}
	}
	mustInvoke(t, f.terminal, "run", "create", "other")
	args := []string{"worker", "start", "other", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "run/task"}
	code, out, stderr := invoke(f.terminal, append(slices.Clone(args), "-dry-run")...)
	if code != 0 || stderr != "" || !strings.Contains(out, `"session_redacted":true`) || !strings.Contains(out, `"mode":"resumed"`) ||
		strings.Contains(out, privateSession) || strings.Contains(out, "session_id") {
		t.Fatalf("dry-run = %d, %s, %q", code, out, stderr)
	}
	f.terminal.start = func(name, _, _, _, _ string, argv []string) (transport.Terminal, error) {
		index := slices.Index(argv, "resume")
		if name == workerName("run", "task") || name != workerName("other", "new") || index < 1 ||
			argv[index+1] != "-C" || argv[len(argv)-1] != privateSession ||
			!strings.Contains(argv[len(argv)-2], `,"other","new"]`) {
			t.Fatalf("resume launch = %q, %q", name, argv)
		}
		return transport.Terminal{ID: "different-terminal", Name: name, Status: "idle"}, nil
	}
	mustInvoke(t, f.terminal, args...)
	for _, output := range append(results, []string{"status", "run"}, []string{"status", "other"}, []string{"run", "events", "other"}, []string{"analytics", "other"}) {
		code, out, stderr := invoke(f.terminal, output...)
		if code != 0 || stderr != "" || strings.Contains(out, privateSession) || strings.Contains(out, "session_id") {
			t.Fatalf("%v = %d, %s, %q", output, code, out, stderr)
		}
	}
	task, err := loadTask("other", "new")
	if err != nil || task.Session.SessionID != privateSession || task.Session.Predecessor != "run/task" {
		t.Fatalf("saved affinity = %+v, %v", task, err)
	}
}

func TestSessionResumeHolderProbes(t *testing.T) {
	for _, test := range []struct {
		name         string
		legacy       bool
		status       string
		probeErr     error
		nilProbe     bool
		malformed    bool
		omitted      bool
		nullTerminal bool
		blocker      string
	}{
		{name: "live process", blocker: codexSessionRunningBlocker},
		{name: "process probe error", probeErr: errors.New("probe failed"), blocker: codexSessionUnverifiableBlocker},
		{name: "no process probe", nilProbe: true, blocker: codexSessionUnverifiableBlocker},
		{name: "malformed terminal", malformed: true, blocker: codexSessionUnverifiableBlocker},
		{name: "omitted terminal", omitted: true, blocker: codexSessionUnverifiableBlocker},
		{name: "null terminal", nullTerminal: true, blocker: codexSessionUnverifiableBlocker},
		{name: "live legacy tab", legacy: true, status: "idle", blocker: codexSessionRunningBlocker},
		{name: "missing legacy tab", legacy: true, probeErr: transport.ErrTerminalMissing},
		{name: "exited legacy tab", legacy: true, status: "exited", blocker: codexSessionUnverifiableBlocker},
		{name: "no legacy tab probe", legacy: true, nilProbe: true, blocker: codexSessionUnverifiableBlocker},
		{name: "legacy tab probe error", legacy: true, probeErr: errors.New("inspect failed"), blocker: codexSessionUnverifiableBlocker},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := sessionFixture(t, "read-only")
			f.terminal.processGone = func(got transport.ProcessIdentity) (bool, error) {
				if test.legacy || got != (transport.ProcessIdentity{PID: 42, StartTime: "fixture"}) {
					t.Fatalf("unexpected process probe: %+v", got)
				}
				return false, test.probeErr
			}
			if test.legacy {
				record, err := recordedTerminal(mustTask(t, "task"))
				if err != nil {
					t.Fatal(err)
				}
				record.ProcessIdentity = transport.ProcessIdentity{}
				if _, err := updateTask("run", "task", func(task *runs.Task) error {
					return storeTerminal(task, record)
				}); err != nil {
					t.Fatal(err)
				}
				inspect := f.terminal.inspect
				f.terminal.inspect = func(terminal transport.Terminal, read bool) (transport.Terminal, error) {
					if terminal.ID == record.ID {
						terminal.Status = test.status
						return terminal, test.probeErr
					}
					return inspect(terminal, read)
				}
				if test.nilProbe {
					f.terminal.inspect = nil
				}
			} else if test.nilProbe {
				f.terminal.processGone = nil
			} else if test.omitted {
				if _, err := updateTask("run", "task", func(task *runs.Task) error {
					task.Terminal = nil
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else if test.nullTerminal {
				if _, err := updateTask("run", "task", func(task *runs.Task) error {
					task.Terminal = json.RawMessage("null")
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else if test.malformed {
				if _, err := updateTask("run", "task", func(task *runs.Task) error {
					task.Terminal = json.RawMessage(`{"pid":"invalid"}`)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			launches := 0
			f.terminal.start = func(name, pane, placement, cwd, harness string, argv []string) (transport.Terminal, error) {
				launches++
				return isolatedTestWorker(name, pane, placement, cwd, harness, argv)
			}
			args := []string{"worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task"}
			for _, flags := range [][]string{{"-dry-run"}, nil} {
				code, out, stderr := invoke(f.terminal, append(slices.Clone(args), flags...)...)
				if test.blocker != "" {
					if code != 1 || strings.TrimSpace(stderr) != test.blocker || launches != 0 {
						t.Fatalf("blocked start = (%d, %q, %q), launches %d", code, out, stderr, launches)
					}
				} else if code != 0 || stderr != "" || !strings.Contains(out, `"mode":"resumed"`) {
					t.Fatalf("resumed start = (%d, %q, %q)", code, out, stderr)
				}
			}
			if test.blocker == "" && launches != 1 {
				t.Fatalf("launches = %d, want 1", launches)
			}
		})
	}
}

func TestSessionResumeUnlaunchedHolderDoesNotBlock(t *testing.T) {
	f := sessionFixture(t, "read-only")
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
	if _, err := runs.UpdateWithStateLock("run", func(run *runs.Run) error {
		run.Tasks["unlaunched"] = &runs.Task{
			ID: "unlaunched", State: "failed", Tree: f.repo, Attempt: 1,
			Config: json.RawMessage(`{"harness":"codex"}`),
			Attempts: map[int]runs.AttemptRecord{
				1: {Evidence: runs.AttemptEvidence{Producer: runs.AttemptProducer{Harness: "codex"}}},
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if holderRecordedLaunch(&runs.Task{Attempts: map[int]runs.AttemptRecord{1: {}}}) {
		t.Fatal("empty attempt reported recorded launch")
	}
	if !holderRecordedLaunch(&runs.Task{Attempts: map[int]runs.AttemptRecord{1: {Response: &runs.Response{Session: privateSession}}}}) {
		t.Fatal("attempt with response missed recorded launch")
	}
	launches := 0
	f.terminal.start = func(name, pane, placement, cwd, harness string, argv []string) (transport.Terminal, error) {
		launches++
		return isolatedTestWorker(name, pane, placement, cwd, harness, argv)
	}
	run, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	if state, _, _ := (cli{terminal: f.terminal}).codexSessionLock(run, "new", privateSession); state != "" {
		t.Fatalf("state = %q, want empty", state)
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task")
	if launches != 1 {
		t.Fatalf("launches = %d, want 1", launches)
	}
}

func TestSessionResumeLegacyRoutedExitUniform(t *testing.T) {
	for _, sameRun := range []bool{true, false} {
		for _, probeErr := range []error{nil, transport.ErrTerminalMissing} {
			name := fmt.Sprintf("same=%t-missing=%t", sameRun, probeErr != nil)
			t.Run(name, func(t *testing.T) {
				f := fixture(t, 3)
				writeRouteFixture(t, "on_startup_failure = 'stop'", "")
				f.terminal.start = isolatedTestWorker
				f.terminal.inspect = sample{state: "done", seq: "10"}.observe
				f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
					return terminal, nil
				}
				holderRun := "run"
				if !sameRun {
					holderRun = "other"
					mustInvoke(t, f.terminal, "run", "create", holderRun)
				}
				mustInvoke(t, f.terminal, "worker", "start", holderRun, "task", "-brief", f.brief, "-category", "implementation")
				var holderID string
				if _, err := runs.UpdateWithStateLock(holderRun, func(run *runs.Run) error {
					task := run.Tasks["task"]
					a := task.Attempts[task.Attempt]
					a.Response = &runs.Response{Session: privateSession, Turn: "first"}
					task.Attempts[task.Attempt] = a
					task.State = "reported"
					record, err := recordedTerminal(task)
					if err != nil {
						return err
					}
					holderID = record.ID
					record.ProcessIdentity = transport.ProcessIdentity{}
					record.Status = "exited"
					return storeTerminal(task, record)
				}); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f.brief, []byte("distinct follow-up instruction\n"), 0600); err != nil {
					t.Fatal(err)
				}
				inspect := f.terminal.inspect
				f.terminal.inspect = func(terminal transport.Terminal, read bool) (transport.Terminal, error) {
					if terminal.ID == holderID {
						terminal.Status = "exited"
						return terminal, probeErr
					}
					return inspect(terminal, read)
				}
				launches := 0
				f.terminal.start = func(name, pane, placement, cwd, harness string, argv []string) (transport.Terminal, error) {
					launches++
					return isolatedTestWorker(name, pane, placement, cwd, harness, argv)
				}
				code, out, stderr := invoke(f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-category", "implementation", "-resume-from", holderRun+"/task")
				if probeErr == nil {
					if code != 1 || strings.TrimSpace(stderr) != codexSessionUnverifiableBlocker || launches != 0 {
						t.Fatalf("legacy exited holder = (%d, %q, %q), launches %d", code, out, stderr, launches)
					}
				} else if code != 0 || stderr != "" || launches != 1 {
					t.Fatalf("missing legacy holder = (%d, %q, %q), launches %d", code, out, stderr, launches)
				}
			})
		}
	}
}

func TestResolveSessionLockPropagatesPreviewError(t *testing.T) {
	f := sessionFixture(t, "read-only")
	run, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	req := runs.Reservation{
		ID: "new", Tree: f.repo, Brief: "distinct",
		Session: &runs.SessionAdmission{Predecessor: "run/task", InstructionDigest: runs.InstructionDigest("distinct")},
	}
	sel := routeSelection{Plan: profile.RoutePlan{Candidates: []profile.Candidate{{}}}}
	// Invalid harness settings force previewSessionPlan error (or incompatible binding).
	// Force JSON unmarshal/session error by supplying a non-existent predecessor run ref via Session.Predecessor.
	req.Session.Predecessor = "run/task"
	req.Session.FallbackFresh = false
	run.Repo = ""
	err = (cli{terminal: f.terminal}).resolveSessionLock(run, &req, sel)
	if err == nil {
		t.Fatal("expected preview error to propagate from resolveSessionLock")
	}
}

func TestSessionResumeReportedCrossRunHolder(t *testing.T) {
	f := sessionFixture(t, "read-only")
	mustInvoke(t, f.terminal, "run", "create", "other")
	f.terminal.process = func(string) transport.ProcessIdentity {
		return transport.ProcessIdentity{PID: 43, StartTime: "branch"}
	}
	mustInvoke(t, f.terminal, "worker", "start", "other", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "run/task")
	code, out, stderr := invoke(terminalAPI{}, "turn", os.Getenv("XDG_STATE_HOME"), "other", "new", codexPayload(t, privateSession, "second", "completed branch", "new follow-up instruction"))
	if code != 0 || out != "" || stderr != "" {
		t.Fatalf("branch receiver = (%d, %q, %q)", code, out, stderr)
	}
	mustInvoke(t, f.terminal, "worker", "report", "other", "new")
	if err := os.WriteFile(f.brief, []byte("another distinct branch instruction\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.terminal.processGone = func(identity transport.ProcessIdentity) (bool, error) { return identity.PID != 43, nil }
	launches := 0
	f.terminal.start = func(name, pane, placement, cwd, harness string, argv []string) (transport.Terminal, error) {
		launches++
		return isolatedTestWorker(name, pane, placement, cwd, harness, argv)
	}
	// Both runs use task ID "new". Only the task in the destination run is excluded.
	args := []string{"worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task"}
	code, out, stderr = invoke(f.terminal, args...)
	if code != 1 || !strings.Contains(stderr, "still holding this session") || launches != 0 {
		t.Fatalf("blocked branch = (%d, %q, %q), launches %d", code, out, stderr, launches)
	}
	ledger, err := runs.Load("run")
	if err != nil || len(ledger.Tasks) != 1 {
		t.Fatalf("blocked branch changed the ledger: %+v, %v", ledger, err)
	}

	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
	mustInvoke(t, f.terminal, args...)
	task := mustTask(t, "new")
	if launches != 1 || task.Session.Mode != runs.SessionResumed || task.Session.ReuseCount != runs.SessionMaxContinuations {
		t.Fatalf("retry launches = %d, affinity = %+v", launches, task.Session)
	}
}

func TestSessionResumeRechecksHolderBeforeLaunch(t *testing.T) {
	f := sessionFixture(t, "read-only")
	probes := 0
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) {
		probes++
		return probes == 1, nil
	}
	f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
		t.Fatal("resumed despite a new lock at launch time")
		return transport.Terminal{}, nil
	}
	code, _, stderr := invoke(f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task")
	task := mustTask(t, "new")
	if code != attentionExit || strings.TrimSpace(stderr) != codexSessionRunningBlocker || probes != 2 ||
		task.State != "failed" || task.Session.InvalidatedReason != runs.SessionMissing || len(task.Terminal) != 0 {
		t.Fatalf("launch recheck = (%d, %q), probes %d, task %+v", code, stderr, probes, task)
	}
}

func TestSessionRedactionWithUnreadableSibling(t *testing.T) {
	f := sessionFixture(t, "read-only")
	const unknown = "undiscovered-native-session"
	const placeholder = "[redacted: incomplete session lookup]"
	text := "diagnostic " + privateSession + " " + unknown
	deliverTurn(t, codexPayload(t, privateSession, unknown, text, "secret prompt"))
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		record, err := recordedTerminal(task)
		if err != nil {
			return err
		}
		record.Kind, record.Reply = text, text
		task.Terminal, err = json.Marshal(record)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, "run", "create", "continuation")
	mustInvoke(t, f.terminal, "worker", "start", "continuation", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "run/task")
	mustInvoke(t, f.terminal, "run", "create", "aaa")
	mustInvoke(t, f.terminal, "run", "create", "observer")
	dir, err := runs.Dir("aaa")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "run.json"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"run", "observer"} {
		ids, err := runs.PrivateSessionIDs(id)
		if err == nil || !ids[privateSession] {
			t.Fatalf("lookup for %s: %v, %v", id, ids, err)
		}
	}
	f.terminal.read = func(transport.Terminal) (string, error) { return text, nil }
	for _, args := range [][]string{
		{"status", "run"},
		{"worker", "inspect", "run", "task"},
		{"result", "run", "task"},
		{"worker", "result", "run", "task"},
	} {
		code, out, stderr := invoke(f.terminal, args...)
		if code != 0 || stderr != "" || !strings.Contains(out, placeholder) ||
			strings.Contains(out, privateSession) || strings.Contains(out, unknown) {
			t.Fatalf("%v = %d, %s, %q", args, code, out, stderr)
		}
		if args[0] == "status" && (!strings.Contains(out, `"kind":"`+placeholder+`"`) ||
			!strings.Contains(out, `"reply":"`+placeholder+`"`)) {
			t.Fatalf("status terminal text was not redacted: %s", out)
		}
	}
	f.terminal.read = func(transport.Terminal) (string, error) { return "", errors.New(text) }
	code, _, stderr := invoke(f.terminal, "worker", "inspect", "run", "task")
	if code != 1 || strings.TrimSpace(stderr) != placeholder {
		t.Fatalf("incomplete diagnostic = %d, %q", code, stderr)
	}
}

func TestSessionRedactsFreshSiblingReceiptsAndAttribution(t *testing.T) {
	f := sessionFixture(t, "read-only")
	const priorSession = "prior-native-session-marker"
	task := mustTask(t, "task")
	response := task.Attempts[1].Response
	if (task.Session != nil && task.Session.SessionID != "") || response == nil || response.Session != privateSession {
		t.Fatalf("expected a fresh receipt, got session %+v, response %+v", task.Session, response)
	}
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		entry := task.Attempts[1]
		entry.PriorTurns = append(entry.PriorTurns, runs.ResponseTurn{
			Session: priorSession, Turn: "earlier", Terminal: entry.Response.Terminal,
		})
		task.SaveAttempt(1, entry)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, "run", "create", "other")
	mustInvoke(t, f.terminal, "worker", "start", "other", "work", "-brief", f.brief, "-sandbox", "read-only")
	text := "diagnostic " + privateSession + " " + priorSession
	payload := codexPayload(t, "other-session", text, text, "new follow-up instruction")
	if code, out, stderr := invoke(f.terminal, "turn", os.Getenv("XDG_STATE_HOME"), "other", "work", payload); code != 0 ||
		out != "" || stderr != "" {
		t.Fatalf("turn = (%d, %q, %q)", code, out, stderr)
	}
	mustInvoke(t, f.terminal, "worker", "report", "other", "work", "-revision", f.revision)
	mustInvoke(t, f.terminal, "worker", "review", "other", "work", "-revision", f.revision,
		"-decision", "exception", "-reason", text, "-rule", text)
	finding, operation := "finding-"+privateSession, "operation-"+privateSession
	review := []string{"worker", "review", "other", "work", "-revision", f.revision,
		"-decision", "changes-requested", "-finding", finding, "-op-id", operation}
	mustInvoke(t, f.terminal, review...)
	f.terminal.read = func(transport.Terminal) (string, error) { return text, nil }
	for _, args := range [][]string{
		{"status", "other"},
		{"worker", "inspect", "other", "work"},
		{"result", "other", "work"},
		{"worker", "result", "other", "work"},
	} {
		code, out, stderr := invoke(f.terminal, args...)
		if code != 0 || stderr != "" || strings.Contains(out, privateSession) || strings.Contains(out, priorSession) ||
			!strings.Contains(out, "diagnostic [redacted session] [redacted session]") {
			t.Fatalf("%v = (%d, %s, %q)", args, code, out, stderr)
		}
	}
	checkAttribution := func(wantText, wantFinding, wantOperation string) {
		t.Helper()
		code, out, stderr := invoke(f.terminal, "status", "other")
		var status runStatus
		err := json.Unmarshal([]byte(out), &status)
		if code != 0 || stderr != "" || err != nil || status.Run == nil || status.Attribution == nil ||
			len(status.Attribution.Dispositions) != 2 || len(status.Attribution.Exceptions) != 1 ||
			len(status.Attribution.Defects) != 1 || strings.Contains(out, privateSession) {
			t.Fatalf("status = (%d, %s, %q), decode %v", code, out, stderr, err)
		}
		d, e := status.Attribution.Dispositions[0], status.Attribution.Exceptions[0]
		if d.Reason != wantText || d.Rule != wantText || e.Reason != wantText || e.Rule != wantText {
			t.Fatalf("attribution = %+v, %+v", d, e)
		}
		change := status.Attribution.Dispositions[1]
		if !slices.Equal(change.FindingIDs, []string{wantFinding}) || change.OperationID != wantOperation ||
			status.Attribution.Defects[0].FindingID != wantFinding ||
			status.Tasks["work"].Attempts[1].Evidence.OperationID != wantOperation {
			t.Fatalf("attribution IDs were not redacted: %s", out)
		}
		code, out, stderr = invoke(f.terminal, "result", "other", "work")
		var result resultEvidence
		if err := json.Unmarshal([]byte(out), &result); code != 0 || stderr != "" || err != nil ||
			result.OperationID != wantOperation || strings.Contains(out, privateSession) {
			t.Fatalf("result = (%d, %s, %q), decode %v", code, out, stderr, err)
		}
	}
	checkAttribution("diagnostic [redacted session] [redacted session]", "finding-[redacted session]", "operation-[redacted session]")
	run, err := runs.Load("other")
	if err != nil {
		t.Fatal(err)
	}
	disposition := run.Attribution.Dispositions[1]
	if !slices.Equal(disposition.FindingIDs, []string{finding}) || disposition.OperationID != operation ||
		disposition.OperationDigest == "" || run.Attribution.Defects[0].FindingID != finding ||
		run.Tasks["work"].Attempts[1].Evidence.OperationID != operation {
		t.Fatalf("persisted attribution IDs = %+v", disposition)
	}
	otherDir, err := runs.Dir("other")
	if err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(otherDir, "run.json")
	before := readTestFile(t, ledger)
	mustInvoke(t, f.terminal, review...)
	if !slices.Equal(before, readTestFile(t, ledger)) {
		t.Fatal("operation replay changed the persisted ledger")
	}
	mustInvoke(t, f.terminal, "run", "create", "damaged")
	dir, err := runs.Dir("damaged")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "run.json"), 0644); err != nil {
		t.Fatal(err)
	}
	const incomplete = "[redacted: incomplete session lookup]"
	checkAttribution(incomplete, incomplete, incomplete)
	if !slices.Equal(before, readTestFile(t, ledger)) {
		t.Fatal("public output changed the persisted ledger")
	}
}

func TestSessionRunProbeRedactsPrivateDiagnostics(t *testing.T) {
	for _, probeErr := range []error{transport.ErrProtocol, errors.New("temporary probe failure")} {
		t.Run(probeErr.Error(), func(t *testing.T) {
			f := sessionFixture(t, "read-only")
			mustInvoke(t, f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task")
			f.terminal.inspectContext = func(context.Context, transport.Terminal, bool) (transport.Terminal, error) {
				return transport.Terminal{}, fmt.Errorf("probe mentioned %s: %w", privateSession, probeErr)
			}
			run, err := runs.Load("run")
			if err != nil {
				t.Fatal(err)
			}
			cursor := run.EventPage(nil, 1).Cursor
			_, err = (cli{terminal: f.terminal}).waitRun(context.Background(), "run", &cursor, 3*time.Second)
			if err == nil || strings.Contains(err.Error(), privateSession) || !strings.Contains(err.Error(), "[redacted session]") {
				t.Fatalf("raw probe error = %v", err)
			}
			code, out, stderr := invoke(f.terminal, "run", "wait", "run", "-since", cursor, "-timeout", "3s")
			if code != 1 || out != "" || strings.Contains(stderr, privateSession) ||
				!strings.Contains(stderr, "[redacted session]") || !strings.Contains(stderr, probeErr.Error()) {
				t.Fatalf("probe diagnostic = %d, %s, %q", code, out, stderr)
			}
		})
	}
}

func TestSessionPreDispatchDriftFallback(t *testing.T) {
	f := sessionFixture(t, "read-only")
	launches, sends := 0, 0
	f.terminal.start = func(name, _, _, _, _ string, argv []string) (transport.Terminal, error) {
		launches++
		if launches == 1 && !slices.Contains(argv, privateSession) || launches == 2 && slices.Contains(argv, privateSession) {
			t.Fatalf("launch %d argv = %q", launches, argv)
		}
		return transport.Terminal{ID: name, Name: name, Status: "idle"}, nil
	}
	f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
		if launches == 1 {
			f.git(t, "commit", "--allow-empty", "-m", "HEAD drift before the first send")
		}
		return doneTerminal(terminal, true)
	}
	f.terminal.send = func(terminal transport.Terminal, brief string, _ time.Duration) (transport.Terminal, error) {
		sends++
		if launches != 2 || !strings.Contains(brief, "Session handoff") || strings.Contains(brief, privateSession) {
			t.Fatalf("unexpected submitted brief: %q, launches %d", brief, launches)
		}
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task", "-fallback-fresh")
	run, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	original := run.Tasks["new"]
	fallback := run.Tasks[routeSuccessorID("new", "run/new", 1)]
	if launches != 2 || sends != 1 || original.Session.InvalidatedReason != runs.SessionRevisionChanged ||
		original.State != "active" || fallback == nil || fallback.Replaces != "run/new" ||
		fallback.Session.Mode != runs.SessionFallbackFresh || fallback.Session.SessionID != "" {
		t.Fatalf("launches=%d sends=%d original=%+v fallback=%+v", launches, sends, original, fallback)
	}
}

func TestSessionPreDispatchSettingsChangedRefusesFallback(t *testing.T) {
	for _, drift := range []string{"effort bounds", "effort bounds and revision", "route plan and revision"} {
		t.Run(drift, func(t *testing.T) {
			f := sessionFixtureWithProfile(t, "read-only", "[profiles.default]\neffort = 'high'\n")
			start := []string{"worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task", "-fallback-fresh"}
			preview := readRoutePreview(t, f.terminal, append(slices.Clone(start), "-dry-run")...)
			if preview.Route.Token == "" {
				t.Fatal("expected a token before changing settings")
			}
			launches := 0
			f.terminal.start = func(name, _, _, _, _ string, argv []string) (transport.Terminal, error) {
				launches++
				if launches != 1 || !slices.Contains(argv, privateSession) {
					t.Fatalf("unexpected launch %d", launches)
				}
				return transport.Terminal{ID: name, Name: name, Status: "idle"}, nil
			}
			f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
				if strings.Contains(drift, "revision") {
					f.git(t, "commit", "--allow-empty", "-m", "HEAD drift before the first send")
				}
				config := "[profiles.default]\neffort = 'medium'\nmaximum_effort = 'medium'\n"
				if drift == "route plan and revision" {
					config = "[profiles.default]\neffort = 'high'\nguidance = 'updated advice'\n"
				}
				writeProfileConfig(t, config)
				return doneTerminal(terminal, true)
			}
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				t.Fatal("sent a brief after the route changed")
				return terminal, nil
			}
			code, out, stderr := invoke(f.terminal, append(start, "-route-token", preview.Route.Token)...)
			if code != 1 || out != "" || !strings.Contains(stderr, runs.SessionSettingsChanged.Error()) || launches != 1 {
				t.Fatalf("start = (%d, %q, %q), launches=%d", code, out, stderr, launches)
			}
			run, err := runs.Load("run")
			if err != nil {
				t.Fatal(err)
			}
			task := run.Tasks["new"]
			record, err := recordedTerminal(task)
			if err != nil || record.Dispatch != pending || len(run.Tasks) != 2 || !task.Attempts[1].Evidence.Timing.DispatchAt.IsZero() {
				t.Fatalf("dispatch or fallback was reserved after settings changed: %+v, %v", record, err)
			}
		})
	}
}

func TestSessionUncertainDeliveryNoFallback(t *testing.T) {
	f := sessionFixture(t, "read-only")
	sends, launches := 0, 0
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		launches++
		return transport.Terminal{ID: name, Name: name, Status: "idle"}, nil
	}
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		sends++
		return terminal, errors.New("unconfirmed delivery")
	}
	code, _, _ := invoke(f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task", "-fallback-fresh")
	if code != attentionExit {
		t.Fatalf("uncertain start exit = %d", code)
	}
	f.git(t, "commit", "--allow-empty", "-m", "Drift after send")
	code, _, _ = invoke(f.terminal, "worker", "send", "run", "new", "-brief", f.brief)
	task := mustTask(t, "new")
	record, err := recordedTerminal(task)
	if code != attentionExit || sends != 1 || launches != 1 || err != nil || record.Dispatch != sending ||
		task.State != "uncertain" || task.Session.InvalidatedReason != "" {
		t.Fatalf("uncertain delivery = %d, launches %d, sends %d, %s, %+v", code, launches, sends, task.State, record)
	}
	code, _, stderr := invoke(f.terminal, "worker", "start", "run", "sibling", "-brief", f.brief, "-sandbox", "read-only",
		"-resume-from", "task", "-fallback-fresh")
	ledger, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	if code != 1 || !strings.Contains(stderr, "identical") || launches != 1 || sends != 1 || ledger.Tasks["sibling"] != nil ||
		!slices.Equal(task.Terminal, ledger.Tasks["new"].Terminal) || ledger.Tasks["new"].Attempts[1].Evidence.Timing.DispatchAt.IsZero() {
		t.Fatalf("sibling fallback = %d, %q, launches %d, sends %d", code, stderr, launches, sends)
	}
}

func TestSessionAdmissionFallbackBlocksDuplicateSibling(t *testing.T) {
	f := sessionFixture(t, "read-only")
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		entry := task.Attempts[1]
		expired := time.Now().Add(-runs.SessionIdleTTL - time.Minute)
		entry.Evidence.Timing.ReportedAt = expired
		entry.Evidence.Timing.ResponseAt = expired
		entry.Response.ReceivedAt = expired
		task.SaveAttempt(1, entry)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, "run", "create", "sibling")
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, errors.New("unconfirmed delivery")
	}
	args := []string{"-brief", f.brief, "-sandbox", "read-only", "-resume-from", "run/task", "-fallback-fresh"}
	code, _, stderr := invoke(f.terminal, append([]string{"worker", "start", "sibling", "first"}, args...)...)
	task, err := loadTask("sibling", "first")
	if code != attentionExit || err != nil {
		t.Fatalf("fallback start = %d, %q, task error %v", code, stderr, err)
	}
	record, err := recordedTerminal(task)
	if err != nil || record.Dispatch != sending || task.Session.Mode != runs.SessionFallbackFresh ||
		task.Session.InvalidatedReason != runs.SessionExpired || task.Session.LineageRoot != "run/task" ||
		task.Session.SessionID != "" || task.Session.ReuseCount != 0 {
		t.Fatalf("fallback ledger = %+v, dispatch %q, error %v", task.Session, record.Dispatch, err)
	}
	f.terminal.start = func(string, string, string, string, string, []string) (transport.Terminal, error) {
		t.Fatal("duplicate sibling was launched")
		return transport.Terminal{}, nil
	}
	code, _, stderr = invoke(f.terminal, append([]string{"worker", "start", "run", "second"}, args...)...)
	if code != 1 || !strings.Contains(stderr, "brief is identical to the brief of sibling/first") {
		t.Fatalf("duplicate fallback = %d, %q", code, stderr)
	}
}

func TestSessionPendingResumeRevalidatesBeforeDelivery(t *testing.T) {
	for _, test := range []struct {
		name   string
		routed bool
		final  bool
		want   runs.SessionInvalidation
	}{
		{"auth.json", false, false, runs.SessionSettingsChanged},
		{"config.toml", true, true, runs.SessionSettingsChanged},
		{"context exhausted", false, false, runs.SessionContextExhausted},
		{"account switch", false, false, runs.SessionSettingsChanged},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := sessionFixture(t, "read-only")
			home := os.Getenv("CODEX_HOME")
			var routeFlags, priorFlags []string
			predecessor := "task"
			if test.routed {
				home = writeRouteFixture(t, "", "")
				priorFlags = []string{"-category", "implementation", "-profile", "first"}
				predecessor = "routed"
				mustInvoke(t, f.terminal, append([]string{"worker", "start", "run", predecessor, "-brief", f.brief}, priorFlags...)...)
				payload := codexPayload(t, privateSession, "routed", "done", "new follow-up instruction")
				if err := receiveTurn([]string{os.Getenv("XDG_STATE_HOME"), "run", predecessor, payload}, strings.NewReader("")); err != nil {
					t.Fatal(err)
				}
				mustInvoke(t, f.terminal, "worker", "report", "run", predecessor)
				if err := os.WriteFile(f.brief, []byte("distinct routed follow-up\n"), 0600); err != nil {
					t.Fatal(err)
				}
				routeFlags = []string{"-profile", "first", "-replaces", predecessor}
			}
			launches := 0
			f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
				launches++
				return transport.Terminal{ID: name, Name: name, Status: "blocked", Kind: "startup/trust"}, nil
			}
			args := []string{"worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", predecessor}
			if test.name == "account switch" {
				args = append(args, "-fallback-fresh")
			}
			if code, _, stderr := invoke(f.terminal, append(args, routeFlags...)...); code != attentionExit {
				t.Fatalf("startup dialog = %d, %q", code, stderr)
			}
			mutate := func() {
				if test.want == runs.SessionContextExhausted {
					if _, err := updateTask("run", "new", func(task *runs.Task) error {
						task.MarkSessionContextExhausted()
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				} else if test.name == "account switch" {
					t.Setenv("CODEX_HOME", t.TempDir())
				} else if err := os.WriteFile(filepath.Join(home, test.name), []byte("changed = true\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if !test.final {
				mutate()
			}
			f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
				if test.final {
					mutate()
				}
				return doneTerminal(terminal, true)
			}
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				t.Fatal("submitted a brief with an invalid session binding")
				return terminal, nil
			}
			code, _, stderr := invoke(f.terminal, "worker", "send", "run", "new", "-brief", f.brief)
			task := mustTask(t, "new")
			record, err := recordedTerminal(task)
			if code != 1 || !strings.Contains(stderr, test.want.Error()) || task.Session.InvalidatedReason != test.want || launches != 1 ||
				err != nil || record.Dispatch != pending || !task.Attempts[1].Evidence.Timing.DispatchAt.IsZero() {
				t.Fatalf("pending resume = %d, %q, dispatch=%s, invalidation=%s", code, stderr, record.Dispatch, task.Session.InvalidatedReason)
			}
		})
	}
}

func TestSessionPendingProfileModelChange(t *testing.T) {
	for _, test := range []struct {
		harness  string
		override bool
	}{
		{harness: "codex"},
		{harness: "claude"},
		{harness: "codex", override: true},
	} {
		t.Run(fmt.Sprintf("%s/override=%t", test.harness, test.override), func(t *testing.T) {
			f := fixture(t, 4)
			t.Setenv("CODEX_HOME", t.TempDir())
			for _, name := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
				t.Setenv(name, "")
			}
			if test.harness == "claude" {
				if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), "bin", "claude"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			profile := "[profiles.default]\nharness = '" + test.harness + "'\n"
			if err := os.WriteFile(".koryphos.toml", []byte(profile), 0600); err != nil {
				t.Fatal(err)
			}
			var overrides []string
			if test.override {
				overrides = []string{"-model", "pinned-model"}
			}
			f.terminal.start = isolatedTestWorker
			f.terminal.process = func(string) transport.ProcessIdentity {
				return transport.ProcessIdentity{PID: 42, StartTime: "fixture"}
			}
			f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
			f.terminal.inspect = sample{state: "done", seq: "10"}.observe
			sends := 0
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				sends++
				return terminal, nil
			}
			mustInvoke(t, f.terminal, append([]string{"worker", "start", "run", "task", "-brief", f.brief}, overrides...)...)
			if test.harness == "claude" {
				payload := fmt.Sprintf(`{"hook_event_name":"Stop","session_id":%q,"last_assistant_message":"done"}`, privateSession)
				if err := receiveTurn([]string{os.Getenv("XDG_STATE_HOME"), "run", "task"}, strings.NewReader(payload)); err != nil {
					t.Fatal(err)
				}
			} else {
				deliverTurn(t, codexPayload(t, privateSession, "first", "done", "secret prompt"))
			}
			mustInvoke(t, f.terminal, "worker", "report", "run", "task")
			if err := os.WriteFile(f.brief, []byte("new follow-up instruction\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
				return transport.Terminal{ID: name, Name: name, Status: "blocked", Kind: "startup/trust"}, nil
			}
			args := []string{"worker", "start", "run", "new", "-brief", f.brief, "-resume-from", "task"}
			if code, _, stderr := invoke(f.terminal, append(args, overrides...)...); code != attentionExit {
				t.Fatalf("startup dialog = %d, %q", code, stderr)
			}
			if err := os.WriteFile(".koryphos.toml", []byte(profile+"model = 'another-model'\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f.terminal.inspect = sample{state: "done", seq: "11"}.observe
			code, _, stderr := invoke(f.terminal, "worker", "send", "run", "new", "-brief", f.brief)
			task := mustTask(t, "new")
			if test.override {
				if code != 0 || sends != 2 || task.Session.Binding.Model != "pinned-model" {
					t.Fatalf("explicit model = %d, %q, sends %d, model %q", code, stderr, sends, task.Session.Binding.Model)
				}
			} else if code != 1 || !strings.Contains(stderr, "settings_changed") || sends != 1 ||
				task.Session.InvalidatedReason != runs.SessionSettingsChanged || !task.Attempts[1].Evidence.Timing.DispatchAt.IsZero() {
				t.Fatalf("model drift = %d, %q, sends %d, invalidation %q", code, stderr, sends, task.Session.InvalidatedReason)
			}
		})
	}
}

func TestSessionPreLaunchFailureFallsBack(t *testing.T) {
	f := sessionFixture(t, "workspace-write")
	f.terminal.process = func(string) transport.ProcessIdentity {
		return transport.ProcessIdentity{PID: 9000, StartTime: "confirmed"}
	}
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
	launches := 0
	f.terminal.start = func(name, _, _, _, _ string, argv []string) (transport.Terminal, error) {
		launches++
		status := "idle"
		if slices.Contains(argv, privateSession) {
			status = "exited"
		}
		return transport.Terminal{ID: name, Name: name, Status: status}, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-resume-from", "task", "-fallback-fresh")
	if task := mustTask(t, "new"); launches != 2 || task.State != "failed" || task.Session.InvalidatedReason != runs.SessionMissing {
		t.Fatalf("startup failure = launches %d, %+v", launches, task)
	}
}

func TestSessionPublicStatusKeepsObjectives(t *testing.T) {
	f := sessionFixture(t, "read-only")
	code, out, stderr := invoke(f.terminal, "status", "run")
	var status struct {
		Objectives []runs.ObjectiveStatus
	}
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &status) != nil || len(status.Objectives) != 1 || strings.Contains(out, privateSession) {
		t.Fatalf("status = %d, %s, %q", code, out, stderr)
	}
}

func TestSessionDriftKeepsLiveWriter(t *testing.T) {
	f := sessionFixture(t, "workspace-write")
	launches := 0
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		launches++
		return transport.Terminal{ID: name, Name: name, Status: "idle"}, nil
	}
	f.terminal.inspect = func(terminal transport.Terminal, _ bool) (transport.Terminal, error) {
		f.git(t, "commit", "--allow-empty", "-m", "Live writer HEAD drift")
		return doneTerminal(terminal, true)
	}
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		t.Fatal("sent a brief after checkout drift")
		return terminal, nil
	}
	code, _, stderr := invoke(f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-resume-from", "task", "-fallback-fresh")
	task := mustTask(t, "new")
	if code == 0 || launches != 1 || !strings.Contains(stderr, "holds its worktree") || task.State != "active" ||
		task.Session.InvalidatedReason != runs.SessionRevisionChanged {
		t.Fatalf("drift on live writer = %d, %q, launches %d, %s", code, stderr, launches, task.State)
	}
}

func TestSessionDeferredSendFallsBackAfterDrift(t *testing.T) {
	f := sessionFixture(t, "read-only")
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		status := "idle"
		if name == workerName("run", "new") {
			status = "blocked"
		}
		return transport.Terminal{ID: name, Name: name, Status: status}, nil
	}
	code, _, stderr := invoke(f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only",
		"-resume-from", "task", "-fallback-fresh")
	if code != attentionExit {
		t.Fatalf("blocked initial resume = %d, %q", code, stderr)
	}
	f.git(t, "commit", "--allow-empty", "-m", "Drift while first send was deferred")
	mustInvoke(t, f.terminal, "worker", "send", "run", "new", "-brief", f.brief)
	successor := mustTask(t, routeSuccessorID("new", "run/new", 1))
	if successor.Session.Mode != runs.SessionFallbackFresh || successor.Session.InvalidatedReason != runs.SessionRevisionChanged {
		t.Fatalf("deferred fresh fallback = %+v", successor.Session)
	}
}

func TestSessionRoutedLockFallbackUsesOneAttempt(t *testing.T) {
	for _, budget := range []int{1, 2} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			f := fixture(t, 3)
			writeRouteFixture(t, "on_startup_failure = 'stop'", "")
			path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")
			config, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(strings.Replace(string(config), "max_attempts = 2", fmt.Sprintf("max_attempts = %d", budget), 1)), 0600); err != nil {
				t.Fatal(err)
			}
			f.terminal.start = isolatedTestWorker
			f.terminal.inspect = sample{state: "done", seq: "10"}.observe
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				return terminal, nil
			}
			f.terminal.process = func(string) transport.ProcessIdentity {
				return transport.ProcessIdentity{PID: 42, StartTime: "fixture"}
			}
			f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return false, nil }
			mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
			deliverTurn(t, codexPayload(t, privateSession, "first", "completed implementation", "secret prompt"))
			mustInvoke(t, f.terminal, "worker", "report", "run", "task")
			if err := os.WriteFile(f.brief, []byte("a distinct routed brief\n"), 0600); err != nil {
				t.Fatal(err)
			}

			launches := 0
			f.terminal.start = func(name, pane, placement, cwd, harness string, argv []string) (transport.Terminal, error) {
				launches++
				if slices.Contains(argv, "resume") || slices.Contains(argv, privateSession) {
					t.Fatalf("fresh fallback argv = %q", argv)
				}
				return isolatedTestWorker(name, pane, placement, cwd, harness, argv)
			}
			args := []string{"worker", "start", "run", "new", "-brief", f.brief, "-category", "implementation", "-resume-from", "task", "-fallback-fresh"}
			for i, flags := range [][]string{{"-dry-run"}, nil} {
				code, out, stderr := invoke(f.terminal, append(slices.Clone(args), flags...)...)
				if code != 0 || stderr != "" || launches != i || !strings.Contains(out, `"mode":"fallback_fresh"`) ||
					!strings.Contains(out, `"reason":"codex_session_running"`) || !strings.Contains(out, `"invalidated_reason":"session_missing"`) {
					t.Fatalf("fallback = (%d, %q, %q), launches %d", code, out, stderr, launches)
				}
				ledger, err := runs.Load("run")
				if err != nil || len(ledger.Tasks) != i+1 {
					t.Fatalf("fallback ledger = %+v, %v", ledger, err)
				}
			}
			task := mustTask(t, "new")
			if task.Route == nil || task.Route.AttemptsUsed != 1 || task.Route.AttemptBudget != budget ||
				task.Session.SessionID != "" || task.Session.ReuseCount != 0 || !task.Session.ExpiresAt.IsZero() {
				t.Fatalf("fallback route = %+v, affinity = %+v", task.Route, task.Session)
			}
		})
	}
}

func TestSessionRoutedResumeWithReplacement(t *testing.T) {
	for _, budget := range []int{0, 2, 3} {
		t.Run(fmt.Sprintf("budget-%d", budget), func(t *testing.T) {
			testSessionRoutedResumeWithReplacement(t, budget)
		})
	}
}

func testSessionRoutedResumeWithReplacement(t *testing.T, budget int) {
	t.Helper()
	f := fixture(t, 3)
	writeRouteFixture(t, "on_startup_failure = 'stop'", "")
	if budget == 3 {
		path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")
		config, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(config), "max_attempts = 2", "max_attempts = 3", 1)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.terminal.start = isolatedTestWorker
	f.terminal.inspect = sample{state: "done", seq: "10"}.observe
	f.terminal.process = func(string) transport.ProcessIdentity {
		return transport.ProcessIdentity{PID: 9000, StartTime: "confirmed"}
	}
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation", "-profile", "first")
	deliverTurn(t, codexPayload(t, privateSession, "first", "completed implementation", "secret prompt"))
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	if err := os.WriteFile(f.brief, []byte("a distinct routed brief\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"worker", "start", "run", "new", "-brief", f.brief, "-profile", "first", "-replaces", "task", "-resume-from", "run/task"}
	if budget != 0 {
		args = append(args, "-fallback-fresh")
	}
	launches := 0
	f.terminal.start = func(name, _, _, _, _ string, argv []string) (transport.Terminal, error) {
		launches++
		status := "idle"
		if budget != 0 && slices.Contains(argv, privateSession) {
			status = "exited"
		}
		return transport.Terminal{ID: name, Name: name, Status: status}, nil
	}
	code, _, stderr := invoke(f.terminal, args...)
	task := mustTask(t, "new")
	if task.Replaces != "run/task" || task.Session.Mode != runs.SessionResumed || task.Route == nil ||
		task.Route.AttemptsUsed != 2 || task.Route.SelectedProfile != "first" {
		t.Fatalf("routed replacement = %+v", task)
	}
	ledger, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	successorID := routeSuccessorID("new", "run/new", 1)
	successor := ledger.Tasks[successorID]
	switch budget {
	case 0:
		if code != 0 || launches != 1 || successor != nil {
			t.Fatalf("resume = %d, %q, launches %d", code, stderr, launches)
		}
	case 2:
		if code != 1 || !strings.Contains(stderr, "route attempt budget exhausted") || launches != 1 || successor != nil {
			t.Fatalf("exhausted fallback = %d, %q, launches %d", code, stderr, launches)
		}
	case 3:
		decision := ledger.RouteDecisions[len(ledger.RouteDecisions)-1]
		if code != 0 || launches != 2 || successor == nil || successor.Route.AttemptsUsed != 3 ||
			successor.Replaces != "run/new" || successor.Route.LaunchClaimID != "run/"+successorID ||
			decision.Action != "launch_claimed" || decision.Successor != successor.Route.LaunchClaimID || decision.Remaining != 0 {
			t.Fatalf("authorized fallback = %d, %q, launches %d, decision %+v", code, stderr, launches, decision)
		}
	}
}

func TestSessionResumeRejectsReusedTerminal(t *testing.T) {
	f := sessionFixture(t, "read-only")
	f.terminal.start = func(_, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		return transport.Terminal{ID: workerName("run", "task"), Status: "idle"}, nil
	}
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		t.Fatal("sent a brief to the predecessor's terminal")
		return terminal, nil
	}
	code, _, stderr := invoke(f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task")
	task := mustTask(t, "new")
	if code != attentionExit || len(task.Terminal) != 0 || !strings.Contains(stderr, "new terminal") {
		t.Fatalf("reused terminal = %d, %q, %s", code, stderr, task.Terminal)
	}
	code, _, stderr = invoke(f.terminal, "worker", "start", "run", "reviewer", "-brief", f.brief, "-sandbox", "read-only", "-reviews", "task")
	if code != attentionExit || !strings.Contains(stderr, "review_isolation") || len(mustTask(t, "reviewer").Terminal) != 0 {
		t.Fatalf("reused review terminal = %d, %q", code, stderr)
	}
}

func TestSessionFreshLaunchAndRecoveryRejectReusedTerminal(t *testing.T) {
	for _, kind := range []string{"ordinary", "routed", "recovery"} {
		t.Run(kind, func(t *testing.T) {
			f := sessionFixture(t, "read-only")
			mustInvoke(t, f.terminal, "run", "create", "other")
			owner := mustTask(t, "task")
			record, err := recordedTerminal(owner)
			if err != nil {
				t.Fatal(err)
			}
			f.terminal.start = func(_, _, _, _, _ string, _ []string) (transport.Terminal, error) {
				if kind == "recovery" {
					return transport.Terminal{}, errors.New("launch interrupted")
				}
				return record.Terminal, nil
			}
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				t.Fatal("submitted a brief to the existing terminal owner")
				return terminal, nil
			}
			args := []string{"worker", "start", "other", "new", "-brief", f.brief, "-sandbox", "read-only"}
			if kind == "routed" {
				writeRouteFixture(t, "", "")
				args = append(args, "-category", "implementation", "-profile", "first")
			}
			if code, _, stderr := invoke(f.terminal, args...); code != attentionExit {
				t.Fatalf("launch = %d, %q", code, stderr)
			}
			if kind == "recovery" {
				f.terminal.findWorker = func(_, _, _ string) (transport.Terminal, error) { return record.Terminal, nil }
				mustInvoke(t, f.terminal, "resume", "other")
			}
			task, err := loadTask("other", "new")
			if err != nil || task.State != "uncertain" || len(task.Terminal) != 0 || !strings.Contains(task.Blocker, "new terminal") ||
				!task.Attempts[1].Evidence.Timing.DispatchAt.IsZero() {
				t.Fatalf("terminal collision = %+v, %v", task, err)
			}
			if current := mustTask(t, "task"); !slices.Equal(owner.Terminal, current.Terminal) || owner.UpdatedAt != current.UpdatedAt {
				t.Fatal("terminal collision changed the existing owner's evidence")
			}
		})
	}
}

func TestSessionUnverifiedReportCheckpointFailsClosed(t *testing.T) {
	f := sessionFixture(t, "read-only")
	gitDir, parked := filepath.Join(f.repo, ".git"), filepath.Join(t.TempDir(), "git")
	if err := os.Rename(gitDir, parked); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := invoke(f.terminal, "worker", "report", "run", "task")
	if err := os.Rename(parked, gitDir); err != nil {
		t.Fatal(err)
	}
	task := mustTask(t, "task")
	if code != 0 || task.CheckpointRevision != "" || !task.CheckpointUnverified {
		t.Fatalf("failed probe checkpoint = %d, %q, %q, unverified=%t", code, stderr, task.CheckpointRevision, task.CheckpointUnverified)
	}
	code, _, stderr = invoke(f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task")
	if code != 1 || !strings.Contains(stderr, string(runs.SessionRevisionChanged)) {
		t.Fatalf("resume from unverified checkpoint = %d, %q", code, stderr)
	}
}

func TestSessionRetireRecordsVerifiedCheckpoint(t *testing.T) {
	f := fixture(t, 1)
	f.terminal.start = func(_, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		return transport.Terminal{}, errors.New("launch interrupted")
	}
	if code, _, stderr := invoke(f.terminal, "worker", "start", "run", "task", "-brief", f.brief); code != attentionExit {
		t.Fatalf("launch = %d, %q", code, stderr)
	}
	f.git(t, "commit", "--allow-empty", "-m", "Change during worker attempt")
	head := f.git(t, "rev-parse", "HEAD")
	mustInvoke(t, f.terminal, "worker", "retire", "run", "task", "-reason", "worker stopped", "-confirm-stopped")
	if task := mustTask(t, "task"); task.State != "retired" || task.CheckpointRevision != head || task.CheckpointUnverified {
		t.Fatalf("retirement checkpoint = %+v", task)
	}
}

func TestSessionTightenedEffortBounds(t *testing.T) {
	config := func(minimum, maximum string) string {
		return fmt.Sprintf("[profiles.default]\neffort = 'high'\nminimum_effort = %q\nmaximum_effort = %q\n", minimum, maximum)
	}
	for _, tc := range []struct{ name, minimum, maximum, diagnostic string }{
		{"higher minimum", "high", "xhigh", ""},
		{"lower maximum", "medium", "high", ""},
		{"out of range", "medium", "medium", "above maximum_effort"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := sessionFixtureWithProfile(t, "read-only", config("medium", "xhigh"))
			f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
				return transport.Terminal{ID: name, Name: name, Status: "blocked", Kind: "startup/trust"}, nil
			}
			start := func(task string) []string {
				return []string{"worker", "start", "run", task, "-brief", f.brief, "-sandbox", "read-only", "-resume-from", "task"}
			}
			if code, _, stderr := invoke(f.terminal, start("pending")...); code != attentionExit {
				t.Fatalf("resume before tightening = %d, %q", code, stderr)
			}
			pending := mustTask(t, "pending")
			if _, err := resolveSessionRoute(pending); err != nil {
				t.Fatalf("pending resume before tightening: %v", err)
			}

			writeProfileConfig(t, config(tc.minimum, tc.maximum))
			for _, dryRun := range []bool{false, true} {
				args := start("another")
				if dryRun {
					args = append(args, "-dry-run")
				}
				code, out, stderr := invoke(f.terminal, args...)
				if code != 1 || out != "" || !strings.Contains(stderr, "settings_changed") ||
					!strings.Contains(stderr, tc.diagnostic) {
					t.Fatalf("start after tightening, dry-run=%t = (%d, %q, %q)", dryRun, code, out, stderr)
				}
			}
			if _, err := resolveSessionRoute(pending); !errors.Is(err, runs.SessionSettingsChanged) {
				t.Fatalf("pending route after tightening = %v", err)
			}
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				t.Fatal("sent a brief after the configured effort bounds changed")
				return terminal, nil
			}
			code, _, stderr := invoke(f.terminal, "worker", "send", "run", "pending", "-brief", f.brief)
			task := mustTask(t, "pending")
			if code != 1 || !strings.Contains(stderr, "settings_changed") || task.Session.InvalidatedReason != runs.SessionSettingsChanged ||
				!task.Attempts[1].Evidence.Timing.DispatchAt.IsZero() {
				t.Fatalf("pending dispatch = (%d, %q), invalidation=%q", code, stderr, task.Session.InvalidatedReason)
			}
		})
	}
}

func TestSessionGuidanceRedaction(t *testing.T) {
	guidance := "Advisory text\nwith \"session " + privateSession + "\""
	f := sessionFixtureWithProfile(t, "read-only", fmt.Sprintf(`[profiles.default]
sandbox = "read-only"
guidance = %q
[routing]
max_attempts = 2
`, guidance))
	task := mustTask(t, "task")
	if task.Route == nil || task.Route.Settings.Guidance != guidance || !strings.Contains(string(task.Config), privateSession) {
		t.Fatal("fixture did not record the guidance in task settings")
	}
	assertStatus := func(want string) {
		t.Helper()
		code, out, stderr := invoke(f.terminal, "status", "run")
		var run runs.Run
		if err := json.Unmarshal([]byte(out), &run); code != 0 || stderr != "" || err != nil ||
			strings.Contains(out, privateSession) || len(run.RouteDecisions) == 0 {
			t.Fatalf("status = (%d, %s, %q), decode: %v", code, out, stderr, err)
		}
		var settings profile.Settings
		public := run.Tasks["task"]
		if public == nil || public.Route == nil || public.Route.Settings.Guidance != want ||
			json.Unmarshal(public.Config, &settings) != nil || settings.Guidance != want || settings.Sandbox != "read-only" {
			t.Fatalf("public task guidance failed to redact or re-encode")
		}
		decision := run.RouteDecisions[0]
		if decision.Profile == nil || decision.Profile.Settings.Guidance != want {
			t.Fatalf("public route decision guidance did not use the session redactor")
		}
	}
	assertStatus(strings.ReplaceAll(guidance, privateSession, "[redacted session]"))
	mustInvoke(t, f.terminal, "run", "create", "unreadable")
	dir, err := runs.Dir("unreadable")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "run.json"), 0644); err != nil {
		t.Fatal(err)
	}
	assertStatus("[redacted: incomplete session lookup]")
	if saved := mustTask(t, "task"); saved.Route.Settings.Guidance != guidance ||
		string(saved.Config) != string(task.Config) {
		t.Fatal("public redaction mutated saved guidance")
	}
	code, out, stderr := invoke(f.terminal, "analytics", "run")
	if code != 0 || stderr != "" || strings.Contains(out, "guidance") || strings.Contains(out, "Advisory text") ||
		strings.Contains(out, privateSession) {
		t.Fatalf("analytics exposed guidance: (%d, %s, %q)", code, out, stderr)
	}
}

func TestSessionGuidanceRedactionPreservesConfigJSON(t *testing.T) {
	raw := json.RawMessage(`{"guidance":null,"sequence":9007199254740993,"extra":[{"guidance":"use id\u0022x","flag":true}]}`)
	overrides := profile.Settings{Guidance: `use id"x`}
	task := &runs.Task{Config: raw, Session: &runs.SessionAffinity{
		Resolution: &runs.SessionResolution{Invocation: overrides, Worker: overrides},
	}}
	ids := map[string]bool{`id"x`: true}
	public := redactSessionOutput(task, ids, nil).(*runs.Task)
	want := `{"extra":[{"flag":true,"guidance":"use [redacted session]"}],"guidance":null,"sequence":9007199254740993}`
	if string(public.Config) != want || !strings.Contains(string(task.Config), `id\u0022x`) {
		t.Fatalf("public config = %s, stored config = %s", public.Config, task.Config)
	}
	if public.Session.Resolution.Invocation.Guidance != "use [redacted session]" ||
		public.Session.Resolution.Worker.Guidance != "use [redacted session]" ||
		task.Session.Resolution.Invocation != overrides || task.Session.Resolution.Worker != overrides {
		t.Fatal("session resolution guidance was exposed or the original overrides changed")
	}
}

func TestGuidanceRedactionAcrossPublicOutputs(t *testing.T) {
	canonical, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(canonical, alias); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(alias, "nested")
	guidance := fmt.Sprintf("Advisory: use %s, %s, %s with %s", alias, child, canonical, privateSession)
	f := sessionFixtureWithProfile(t, "read-only", fmt.Sprintf(`[accounts]
alias = %q
nested = %q
[profiles.default]
sandbox = "read-only"
guidance = %q
[routing]
max_attempts = 2
`, alias, child, guidance))
	f.terminal.doctor = func() (string, error) { return "fixture transport", nil }
	f.terminal.read = func(transport.Terminal) (string, error) { return "", nil }
	writeProfileTestFile(t, filepath.Join(os.Getenv("HOME"), "bin", "codex"), "#!/bin/sh\nexit 0\n", 0700)
	mustInvoke(t, f.terminal, "run", "create", "sibling")
	mustInvoke(t, f.terminal, "worker", "start", "sibling", "other", "-brief", f.brief)
	stored, err := runs.Load("sibling")
	if err != nil {
		t.Fatal(err)
	}
	routeArgs := []string{"profiles", "route"}
	checks := []struct {
		args []string
		code int
		min  int
	}{
		{[]string{"worker", "start", "sibling", "preview", "-brief", f.brief, "-dry-run"}, 0, 3},
		{[]string{"worker", "start", "sibling", "stop", "-brief", f.brief, "-worker-sandbox", "workspace-write"}, attentionExit, 2},
		{routeArgs, 0, 3},
		{[]string{"profiles", "list", "-details"}, 0, 1},
		{[]string{"doctor", "-profile", "default"}, 0, 1},
		{[]string{"status", "sibling"}, 0, 3},
		{[]string{"worker", "inspect", "sibling", "other"}, 0, 2},
	}
	assertRedacted := func(want string) {
		t.Helper()
		for _, check := range checks {
			code, out, stderr := invoke(f.terminal, check.args...)
			var value any
			if err := json.Unmarshal([]byte(out), &value); err != nil || code != check.code {
				t.Fatalf("%v = (%d, %q, %q), decode: %v", check.args, code, out, stderr, err)
			}
			count := 0
			var visit func(any)
			visit = func(value any) {
				switch node := value.(type) {
				case map[string]any:
					for key, child := range node {
						if key == "guidance" {
							count++
							if child != want {
								t.Errorf("%v guidance = %q, want %q", check.args, child, want)
							}
						} else if key != "sources" {
							visit(child)
						}
					}
				case []any:
					for _, child := range node {
						visit(child)
					}
				}
			}
			visit(value)
			if count < check.min || strings.Contains(out+stderr, privateSession) ||
				strings.Contains(out+stderr, alias) || strings.Contains(out+stderr, canonical) {
				t.Errorf("%v exposed guidance or skipped a surface (found %d guidance fields)", check.args, count)
			}
		}
	}
	plan, err := profile.ResolveRoute(context.Background(), f.repo, f.repo, profile.RouteRequest{})
	if err != nil {
		t.Fatal(err)
	}
	rawToken := chooseRoute(plan, routeContinuation{}, "", "", f.repo).Token
	assertRedacted("Advisory: use [redacted account path], [redacted account path], [redacted account path] with [redacted session]")
	mustInvoke(t, f.terminal, "run", "create", "damaged")
	dir, err := runs.Dir("damaged")
	if err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(dir, "run.json")
	original, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	writeProfileTestFile(t, ledger, "{broken", 0600)
	assertRedacted("[redacted: incomplete session lookup]")
	for _, args := range [][]string{routeArgs, {"worker", "start", "sibling", "preview", "-brief", f.brief, "-dry-run"}} {
		code, out, stderr := invoke(f.terminal, args...)
		var preview routePreview
		if code != 0 || json.Unmarshal([]byte(out), &preview) != nil || rawToken == "" || preview.Route.Token != rawToken {
			t.Fatalf("%v preview token changed after redaction: (%d, %s, %q)", args, code, out, stderr)
		}
	}
	writeProfileTestFile(t, ledger, string(original), 0600)
	if err := os.Chmod(ledger, 0644); err != nil {
		t.Fatal(err)
	}
	assertRedacted("[redacted: incomplete session lookup]")
	// Doctor without a profile carries no guidance. A damaged ledger must
	// not suppress its transport diagnostic.
	doctor := f.terminal
	doctor.doctor = func() (string, error) { return "", errors.New("transport unavailable") }
	if code, _, stderr := invoke(doctor, "doctor"); code != 1 || strings.TrimSpace(stderr) != "transport unavailable" {
		t.Fatalf("doctor without guidance = (%d, %q)", code, stderr)
	}

	saved, err := runs.Load("sibling")
	if err != nil {
		t.Fatal(err)
	}
	task := saved.Tasks["other"]
	wantStored := fmt.Sprintf("Advisory: use [redacted account path], [redacted account path], [redacted account path] with %s", privateSession)
	if task.Route.Settings.Guidance != wantStored || !sameJSON(task.Config, stored.Tasks["other"].Config) ||
		saved.RouteDecisions[0].Profile.Settings.Guidance != wantStored ||
		strings.Contains(string(task.Config), alias) || strings.Contains(string(task.Config), canonical) {
		t.Fatalf("stored guidance exposed account path or drifted: %q", task.Route.Settings.Guidance)
	}

	// Moving a populated sibling run's ledger aside must trigger incomplete-lookup suppression.
	if err := os.WriteFile(filepath.Join(dir, "task-1.brief"), []byte("brief"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ledger); err != nil {
		t.Fatal(err)
	}
	assertRedacted("[redacted: incomplete session lookup]")
	// Restore the damaged sibling so we can verify historical account paths stay absent after config removal.
	writeProfileTestFile(t, ledger, string(original), 0600)
	if err := os.Remove(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"status", "sibling"}, {"worker", "inspect", "sibling", "other"}} {
		code, out, stderr := invoke(f.terminal, args...)
		if code != 0 || stderr != "" || strings.Contains(out, alias) || strings.Contains(out, canonical) ||
			strings.Contains(out, privateSession) {
			t.Fatalf("%v after config/symlink removal = (%d, %s, %q)", args, code, out, stderr)
		}
	}
}

func TestSessionDeferredFallbackRejectsCategoryRemapping(t *testing.T) {
	f := sessionFixtureWithProfile(t, "read-only", `[profiles.engineer]
sandbox = "read-only"
effort = "high"
[profiles.replacement]
sandbox = "read-only"
effort = "high"
[categories]
implementation = "engineer"
`)
	// Report a predecessor started via the legacy category mapping.
	prevBrief := filepath.Join(filepath.Dir(f.brief), "prev.md")
	writeProfileTestFile(t, prevBrief, "initial category brief\n", 0600)
	mustInvoke(t, f.terminal, "worker", "start", "run", "prev", "-brief", prevBrief, "-category", "implementation", "-sandbox", "read-only")
	payload := codexPayload(t, privateSession, "prev", "done", "initial category brief")
	if err := receiveTurn([]string{os.Getenv("XDG_STATE_HOME"), "run", "prev", payload}, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, "worker", "report", "run", "prev")
	nextBrief := filepath.Join(filepath.Dir(f.brief), "deferred.md")
	writeProfileTestFile(t, nextBrief, "distinct deferred brief\n", 0600)

	launches := 0
	sends := 0
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		launches++
		return transport.Terminal{ID: name, Name: name, Status: "blocked", Kind: "startup/trust"}, nil
	}
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		sends++
		return terminal, nil
	}
	code, _, stderr := invoke(f.terminal, "worker", "start", "run", "new", "-brief", nextBrief, "-category", "implementation", "-sandbox", "read-only",
		"-resume-from", "prev", "-fallback-fresh")
	if code != attentionExit || launches != 1 {
		t.Fatalf("blocked deferred start = (%d, %q), launches=%d", code, stderr, launches)
	}
	// Remap the category while retaining engineer unchanged, then advance HEAD.
	writeProfileConfig(t, `[profiles.engineer]
sandbox = "read-only"
effort = "high"
[profiles.replacement]
sandbox = "read-only"
effort = "high"
[categories]
implementation = "replacement"
`)
	f.git(t, "commit", "--allow-empty", "-m", "Drift after category remapping")
	f.terminal.inspect = sample{state: "idle", seq: "11"}.observe
	code, _, stderr = invoke(f.terminal, "worker", "send", "run", "new", "-brief", nextBrief)
	if code != 1 || !strings.Contains(stderr, "settings_changed") || launches != 1 || sends != 0 {
		t.Fatalf("deferred fallback after category remap = (%d, %q), launches=%d, sends=%d", code, stderr, launches, sends)
	}
}

func TestSessionAdmissionLockFallbackRejectsMidCheckRouteChange(t *testing.T) {
	f := fixture(t, 3)
	writeRouteFixture(t, "on_startup_failure = 'stop'", "")
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")
	baseConfig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.terminal.start = isolatedTestWorker
	f.terminal.inspect = sample{state: "done", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	f.terminal.process = func(string) transport.ProcessIdentity {
		return transport.ProcessIdentity{PID: 42, StartTime: "fixture"}
	}
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return false, nil }
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	deliverTurn(t, codexPayload(t, privateSession, "first", "completed implementation", "secret prompt"))
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	writeProfileTestFile(t, f.brief, "distinct lock fallback brief\n", 0600)

	args := []string{"worker", "start", "run", "new", "-brief", f.brief, "-category", "implementation", "-resume-from", "task", "-fallback-fresh"}
	preview := readRoutePreview(t, f.terminal, append(slices.Clone(args), "-dry-run")...)
	launches, sends := 0, 0
	f.terminal.start = func(name, pane, placement, cwd, harness string, argv []string) (transport.Terminal, error) {
		launches++
		return isolatedTestWorker(name, pane, placement, cwd, harness, argv)
	}
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		sends++
		return terminal, nil
	}
	mutated := false
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) {
		if !mutated {
			mutated = true
			updated := strings.Replace(string(baseConfig), "model = 'first-model'", "model = 'first-model'\nguidance = 'Changed during lock check'", 1)
			if err := os.WriteFile(path, []byte(updated), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return false, nil
	}
	code, _, stderr := invoke(f.terminal, append(args, "-route-token", preview.Route.Token)...)
	task := mustTask(t, "new")
	if code != attentionExit || launches != 0 || sends != 0 || task.State != "failed" ||
		!strings.Contains(task.Blocker, "settings_changed") || !strings.Contains(stderr, "settings_changed") {
		t.Fatalf("admission fallback after route change = (%d, %q), launches=%d, sends=%d, task=%+v", code, stderr, launches, sends, task)
	}
}

func TestSessionResumedLaunchRejectsRouteChangeDuringFinalLockCheck(t *testing.T) {
	f := fixture(t, 3)
	writeRouteFixture(t, "on_startup_failure = 'stop'", "")
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")
	baseConfig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.terminal.start = isolatedTestWorker
	f.terminal.inspect = sample{state: "done", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	f.terminal.process = func(string) transport.ProcessIdentity {
		return transport.ProcessIdentity{PID: 42, StartTime: "fixture"}
	}
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	deliverTurn(t, codexPayload(t, privateSession, "first", "completed implementation", "secret prompt"))
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	writeProfileTestFile(t, f.brief, "distinct resumed brief\n", 0600)

	launches, sends, checks := 0, 0, 0
	f.terminal.start = func(name, pane, placement, cwd, harness string, argv []string) (transport.Terminal, error) {
		launches++
		return isolatedTestWorker(name, pane, placement, cwd, harness, argv)
	}
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		sends++
		return terminal, nil
	}
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) {
		checks++
		if checks == 2 {
			updated := strings.Replace(string(baseConfig), "model = 'first-model'", "model = 'first-model'\nguidance = 'Changed during second lock check'", 1)
			if err := os.WriteFile(path, []byte(updated), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return true, nil
	}
	code, _, stderr := invoke(f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-category", "implementation", "-resume-from", "task")
	task := mustTask(t, "new")
	if checks != 2 || code != attentionExit || launches != 0 || sends != 0 || task.State != "failed" ||
		task.Session.InvalidatedReason != runs.SessionSettingsChanged || !strings.Contains(stderr, "settings_changed") {
		t.Fatalf("final lock-check drift = (%d, %q), checks=%d, launches=%d, sends=%d, task=%+v", code, stderr, checks, launches, sends, task)
	}
}

func TestSessionLegacyV031PendingNamedProfileResolution(t *testing.T) {
	f := sessionFixtureWithProfile(t, "read-only", `[profiles.engineer]
sandbox = "read-only"
effort = "high"
`)
	prevBrief := filepath.Join(filepath.Dir(f.brief), "prev-eng.md")
	writeProfileTestFile(t, prevBrief, "initial engineer brief\n", 0600)
	mustInvoke(t, f.terminal, "worker", "start", "run", "prev", "-brief", prevBrief, "-profile", "engineer", "-sandbox", "read-only")
	payload := codexPayload(t, privateSession, "prev", "done", "initial engineer brief")
	if err := receiveTurn([]string{os.Getenv("XDG_STATE_HOME"), "run", "prev", payload}, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, "worker", "report", "run", "prev")
	nextBrief := filepath.Join(filepath.Dir(f.brief), "pending-eng.md")
	writeProfileTestFile(t, nextBrief, "pending engineer resume brief\n", 0600)

	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		return transport.Terminal{ID: name, Name: name, Status: "blocked", Kind: "startup/trust"}, nil
	}
	code, _, stderr := invoke(f.terminal, "worker", "start", "run", "pending", "-brief", nextBrief, "-profile", "engineer", "-sandbox", "read-only", "-resume-from", "prev")
	if code != attentionExit {
		t.Fatalf("pending named-profile start = (%d, %q)", code, stderr)
	}
	// Strip new fields so SessionResolution matches the v0.3.1 schema.
	if _, err := updateTask("run", "pending", func(task *runs.Task) error {
		task.Session.Resolution.ExplicitProfile = false
		task.Session.Resolution.Profile = ""
		task.Session.Resolution.Category = ""
		task.Session.Resolution.PlanFingerprint = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pending := mustTask(t, "pending")
	if _, err := resolveSessionRoute(pending); err != nil {
		t.Fatalf("v0.3.1 pending named-profile resolveSessionRoute = %v", err)
	}
	sends := 0
	f.terminal.inspect = sample{state: "idle", seq: "11"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		sends++
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "send", "run", "pending", "-brief", nextBrief)
	if sends != 1 {
		t.Fatalf("v0.3.1 pending named-profile sends = %d, want 1", sends)
	}
}

func TestSessionSnapshotSanitizesStoredGuidanceAfterConfigRemoval(t *testing.T) {
	canonical, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(canonical, alias); err != nil {
		t.Fatal(err)
	}
	f := fixture(t, 3)
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
		t.Setenv(key, "")
	}
	configPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")
	guidance := fmt.Sprintf("Prefer %s and %s for this run", alias, canonical)
	writeProfileConfig(t, fmt.Sprintf(`[accounts]
team = %q
[profiles.engineer]
account = "team"
sandbox = "read-only"
guidance = %q
[categories]
implementation = "engineer"
[routing.implementation]
max_attempts = 2
`, alias, guidance))
	f.terminal.start = isolatedTestWorker
	f.terminal.inspect = sample{state: "done", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	f.terminal.process = func(string) transport.ProcessIdentity {
		return transport.ProcessIdentity{PID: 42, StartTime: "fixture"}
	}
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) { return true, nil }
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	deliverTurn(t, codexPayload(t, privateSession, "engineer", "done", "secret prompt"))
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	writeProfileTestFile(t, f.brief, "resume after config delete\n", 0600)

	// Delete config and symlink between route resolution and reservation (during lock check).
	removed := false
	f.terminal.processGone = func(transport.ProcessIdentity) (bool, error) {
		if !removed {
			removed = true
			if err := os.Remove(configPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(alias); err != nil {
				t.Fatal(err)
			}
		}
		return false, nil
	}
	code, _, _ := invoke(f.terminal, "worker", "start", "run", "next", "-brief", f.brief, "-category", "implementation", "-resume-from", "task", "-fallback-fresh")
	if code != attentionExit {
		t.Fatalf("expected failed reservation after config deletion, got code %d", code)
	}
	ledger, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), alias) || strings.Contains(string(data), canonical) {
		t.Fatalf("stored ledger exposed historical account paths after config removal: %s", data)
	}
}
