package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

const privateSession = "5a22389f-private-native-session"

func isolatedTestWorker(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
	return transport.Terminal{ID: name, Name: name, Status: "idle", State: "idle", Sequence: "1"}, nil
}

func sessionFixture(t *testing.T, sandbox string) testFixture {
	t.Helper()
	f := fixture(t, 4)
	home := filepath.Join(os.Getenv("HOME"), ".codex")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	for _, name := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
		t.Setenv(name, "")
	}
	f.terminal.start = isolatedTestWorker
	f.terminal.inspect = sample{state: "done", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-sandbox", sandbox)
	deliverTurn(t, codexPayload(t, privateSession, "first", "completed implementation", "secret prompt"))
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	if checkpoint := mustTask(t, "task").CheckpointRevision; checkpoint != f.revision {
		t.Fatalf("report checkpoint = %q", checkpoint)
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
	for _, output := range [][]string{{"status", "other"}, {"run", "events", "other"}, {"analytics", "other"}, {"worker", "result", "run", "task"}} {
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

func TestSessionRoutedResumeWithReplacement(t *testing.T) {
	f := fixture(t, 3)
	writeRouteFixture(t, "on_startup_failure = 'stop'", "")
	f.terminal.start = isolatedTestWorker
	f.terminal.inspect = sample{state: "done", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation", "-profile", "first")
	deliverTurn(t, codexPayload(t, privateSession, "first", "completed implementation", "secret prompt"))
	mustInvoke(t, f.terminal, "worker", "report", "run", "task")
	if err := os.WriteFile(f.brief, []byte("a distinct routed brief\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "new", "-brief", f.brief, "-profile", "first",
		"-replaces", "task", "-resume-from", "run/task")
	task := mustTask(t, "new")
	if task.Replaces != "run/task" || task.Session.Mode != runs.SessionResumed || task.Route == nil ||
		task.Route.AttemptsUsed != 2 || task.Route.SelectedProfile != "first" {
		t.Fatalf("routed replacement = %+v", task)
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
