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

func writeRouteFixture(t *testing.T, policy, extra string) string {
	t.Helper()
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
		t.Setenv(key, "")
	}
	home := t.TempDir()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`
[accounts]
team = %q
[profiles.first]
account = 'team'
sandbox = 'read-only'
model = 'first-model'
[profiles.second]
account = 'team'
sandbox = 'read-only'
model = 'second-model'
[categories]
implementation = ['first', 'second']
[routing.implementation]
max_attempts = 2
%s
%s
`, home, policy, extra)
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	return home
}

func readRoutePreview(t *testing.T, terminal terminalAPI, args ...string) routePreview {
	t.Helper()
	code, out, stderr := invoke(terminal, args...)
	var preview routePreview
	if err := json.Unmarshal([]byte(out), &preview); code != 0 || stderr != "" || err != nil {
		t.Fatalf("%v = (%d, %s, %q), parse: %v", args, code, out, stderr, err)
	}
	return preview
}

func TestRoutePreviewParityAndPreflightSkips(t *testing.T) {
	f := fixture(t, 3)
	home := writeRouteFixture(t, "on_unavailable = 'fallback'", "")
	bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	log := filepath.Join(filepath.Dir(f.brief), "catalog-calls")
	t.Setenv("ROUTE_TEST_CATALOG_CALLS", log)
	script := `#!/bin/sh
[ "$#" = 2 ] && [ "$1" = debug ] && [ "$2" = models ] || exit 99
printf 'catalog\n' >> "$ROUTE_TEST_CATALOG_CALLS"
printf '%s\n' '{"models":[{"slug":"second-model","supported_reasoning_levels":[{"effort":"high"}]}]}'
`
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	launches := 0
	f.terminal.start = func(name, pane, placement, dir, harness string, argv []string) (transport.Terminal, error) {
		launches++
		requireSameDirectory(t, dir, f.repo)
		if harness != "codex" || !slices.Contains(argv, "second-model") ||
			!slices.Contains(argv, "model_reasoning_effort=high") || !slices.Contains(argv, "read-only") ||
			!strings.HasPrefix(argv[1], "CODEX_HOME=") {
			t.Errorf("preview did not match worker command")
		}
		return transport.Terminal{ID: name, Status: "blocked", Kind: "startup/trust"}, nil
	}
	flags := []string{"-category", "implementation", "-effort", "low", "-worker-effort", "high"}
	profiles := []string{"profiles", "route"}
	start := []string{"worker", "start", "run", "task", "-brief", f.brief}
	preview := readRoutePreview(t, f.terminal, append(profiles, flags...)...)
	dry := readRoutePreview(t, f.terminal, append(append(slices.Clone(start), flags...), "-dry-run")...)
	if launches != 0 || preview.Route.Token == "" || preview.Route.Token != dry.Route.Token ||
		preview.Route.Selected != "second" || preview.Route.Remaining != 2 || preview.Route.Decisions[0].Action != "skip" ||
		preview.Route.Decisions[0].Evidence.Outcome != runs.HarnessUnavailable ||
		preview.Route.Plan.Candidates[0].Sources["effort"] != "worker" {
		t.Fatalf("profiles and dry-run preview mismatch: %+v, %+v", preview, dry)
	}
	ledger, err := runs.Load("run")
	if err != nil || len(ledger.Tasks) != 0 || len(ledger.RouteDecisions) != 0 {
		t.Fatalf("preview mutated run: %+v, %v", ledger, err)
	}
	if calls, err := os.ReadFile(log); err != nil || string(calls) != strings.Repeat("catalog\n", 4) {
		t.Fatalf("preflight calls = %q, %v", calls, err)
	}

	live := append(append(slices.Clone(start), flags...), "-route-token", preview.Route.Token)
	changed := append(slices.Clone(live), "-worker-placement", "right")
	if code, _, diagnostic := invoke(f.terminal, changed...); code != 1 || !strings.Contains(diagnostic, "route decision changed") || launches != 0 {
		t.Fatalf("preview token accepted a changed decision: %d %q", code, diagnostic)
	}
	code, out, stderr := invoke(f.terminal, live...)
	if code != attentionExit || launches != 1 || strings.Contains(out+stderr, home) ||
		strings.Contains(out+stderr, "CODEX_HOME") || !strings.Contains(stderr, "startup/trust") {
		t.Fatalf("live output = %d, %s, %s; launches = %d", code, out, stderr, launches)
	}
	ledger, err = runs.Load("run")
	task := ledger.Tasks["task"]
	if err != nil || task.Route.SelectedProfile != "second" || task.Route.AttemptsUsed != 1 ||
		len(task.Route.PreflightSkips) != 1 || len(ledger.RouteDecisions) != 4 ||
		ledger.RouteDecisions[0].Remaining != 2 || ledger.RouteDecisions[2].Action != "launch_claimed" ||
		ledger.RouteDecisions[3].Evidence.Outcome != runs.AuthPermissionRequired {
		t.Fatalf("route ledger = %+v, %v", ledger, err)
	}
	explicit := readRoutePreview(t, f.terminal, "profiles", "route", "-category", "implementation", "-profile", "default")
	if explicit.Route.Selected != "default" || explicit.Route.Source != "explicit_profile" || len(explicit.Route.Plan.Candidates) != 1 {
		t.Fatalf("explicit default preview = %+v", explicit)
	}
}

func TestRouteConfirmedStartupFallbackAndBudget(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	writeRouteFixture(t, "on_startup_failure = 'fallback'", "")
	var launched []string
	f.terminal.start = func(name, _, _, _, _ string, argv []string) (transport.Terminal, error) {
		launched = append(launched, name)
		if len(launched) == 1 && !slices.Contains(argv, "first-model") ||
			len(launched) == 2 && !slices.Contains(argv, "second-model") {
			t.Errorf("unexpected candidate sequence at launch %d", len(launched))
		}
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	code, _, stderr := invoke(f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	if code != attentionExit || len(launched) != 2 {
		t.Fatalf("confirmed startup fallback = code %d, %q, launched %v", code, stderr, launched)
	}
	ledger, err := runs.Load("run")
	child := ledger.Tasks[routeSuccessorID("task", "run/task", 2)]
	if err != nil || len(ledger.Tasks) != 2 || child == nil || child.Route.AttemptsUsed != 2 ||
		child.Replaces != "run/task" || child.Handoff.Route.ToProfile != "second" ||
		ledger.RouteDecisions[len(ledger.RouteDecisions)-1].Reason != "attempt_budget_exhausted" {
		t.Fatalf("startup outcome ledger = %+v, %v", ledger, err)
	}
	content, err := os.ReadFile(child.Brief)
	if err != nil || !strings.Contains(string(content), "Routing handoff") ||
		!strings.Contains(string(content), f.revision) || !strings.Contains(string(content), "startup_failure") {
		t.Fatalf("handoff content = %q, %v", content, err)
	}
}

func TestRouteEscalationRecoversClaimWithoutAnotherSpawn(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	writeRouteFixture(t, "on_defect = 'escalate'\nescalate_to = 'remediation'", `
[routing.implementation.remediation]
profiles = ['second']
`)
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	checkWorkerResult(t, f.terminal, attentionExit, "task", "terminal exited",
		"worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	repair := filepath.Join(filepath.Dir(f.brief), "repair")
	if err := os.WriteFile(repair, []byte("Repair the confirmed defect in the authorized worktree and rerun the failing check.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	launches := 0
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		launches++
		task := mustTask(t, "repair")
		if task.Route == nil || task.Route.LaunchClaimID != "run/repair" || task.Route.AttemptsUsed != 2 ||
			task.State != "reserved" || task.Route.EvidenceRef != "check:defect" {
			t.Fatalf("launch without committed claim: %+v", task)
		}
		return transport.Terminal{Name: name}, errors.New("private launch diagnostic")
	}
	start := []string{"worker", "start", "run", "repair", "-brief", repair, "-replaces", "task",
		"-phase", "remediation", "-cause", "confirmed_defect", "-because", "check:defect"}
	if code, out, stderr := invoke(f.terminal, start...); code != attentionExit ||
		strings.Contains(out+stderr, "private launch diagnostic") || launches != 1 {
		t.Fatalf("uncertain launch = %d, %s, %s, spawned %d", code, out, stderr, launches)
	}
	if code, _, stderr := invoke(f.terminal, start...); code != 1 || !strings.Contains(stderr, "already has a launch claim") || launches != 1 {
		t.Fatalf("same claim relaunched: %d %q, spawned %d", code, stderr, launches)
	}
	other := slices.Clone(start)
	other[3] = "different-successor"
	if code, _, stderr := invoke(f.terminal, other...); code != 1 || !strings.Contains(stderr, "already has successor") || launches != 1 {
		t.Fatalf("competing claim launched: %d %q, spawned %d", code, stderr, launches)
	}
	f.terminal.findWorker = func(name, tree, harness string) (transport.Terminal, error) {
		if name != workerName("run", "repair") || tree != f.repo || harness != "codex" {
			t.Fatalf("recovery lookup = %s, %s, %s", name, tree, harness)
		}
		return transport.Terminal{Name: name, ID: "recovered", Status: "idle", State: "idle", Sequence: "10"}, nil
	}
	f.terminal.inspect = echoTerminal
	mustInvoke(t, f.terminal, "resume", "run")
	if task := mustTask(t, "repair"); task.State != "active" || task.Route.LaunchClaimID != "run/repair" ||
		!strings.Contains(string(task.Terminal), "recovered") || launches != 1 {
		t.Fatalf("claim recovery = %+v, spawned %d", task, launches)
	}
	reserved, err := os.ReadFile(mustTask(t, "repair").Brief)
	if err != nil {
		t.Fatal(err)
	}
	sends := 0
	f.terminal.send = func(terminal transport.Terminal, brief string, _ time.Duration) (transport.Terminal, error) {
		sends++
		if terminal.ID != "recovered" || brief != string(reserved) || !strings.Contains(brief, "Routing handoff") {
			return terminal, errors.New("recovered send used the wrong terminal or brief")
		}
		return terminal, nil
	}
	send := []string{"worker", "send", "run", "repair", "-brief"}
	if code, _, diagnostic := invoke(f.terminal, append(slices.Clone(send), f.brief)...); code != 1 ||
		!strings.Contains(diagnostic, "brief differs from the reserved brief") || sends != 0 {
		t.Fatalf("changed brief = %d, %q, sends %d", code, diagnostic, sends)
	}
	if err := os.WriteFile(repair, []byte("\n Repair the confirmed defect in the authorized worktree and rerun the failing check. \n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Run("altered reservation", func(t *testing.T) {
		path := mustTask(t, "repair").Brief
		if err := os.WriteFile(path, append(slices.Clone(reserved), '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.WriteFile(path, reserved, 0600); err != nil {
				t.Error(err)
			}
		})
		if code, _, diagnostic := invoke(f.terminal, append(slices.Clone(send), repair)...); code != 1 ||
			!strings.Contains(diagnostic, "brief differs from the reserved brief") || sends != 0 {
			t.Errorf("altered reservation = %d, %q, sends %d", code, diagnostic, sends)
		}
	})
	if sends != 0 {
		return // The unsafe recovery path already consumed this reservation.
	}
	mustInvoke(t, f.terminal, append(send, repair)...)
	record, err := recordedTerminal(mustTask(t, "repair"))
	if err != nil || record.Dispatch != submitted || sends != 1 {
		t.Fatalf("recovered delivery = %+v, %v, sends %d", record, err, sends)
	}
}

func TestRouteEscalationChecksInheritedCodexAccount(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	writeRouteFixture(t, "on_defect = 'escalate'\nescalate_to = 'remediation'", `
[routing.implementation.remediation]
profiles = ['second']
`)
	editRouteFixture(t, func(config string) string {
		return strings.ReplaceAll(config, "account = 'team'\n", "")
	})
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	f.terminal.start = namedIdleWorker
	f.terminal.inspect = echoTerminal
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	prior := mustTask(t, "task").Route
	if prior == nil || prior.AccountBinding != "" || prior.InheritedAccountBinding == "" {
		t.Fatalf("inherited route binding = %+v", prior)
	}
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "report", "run", "task", "-file", f.brief, "-revision", f.revision)

	brief := nextBrief(t, f.brief, 2)
	args := []string{"worker", "start", "run", "repair", "-brief", brief, "-replaces", "task",
		"-phase", "remediation", "-cause", "confirmed_defect", "-because", "check:defect"}
	for _, tc := range []struct {
		name, home, key string
	}{
		{"different home", t.TempDir(), ""},
		{"missing home", filepath.Join(home, "missing"), ""},
		{"API key", home, "fixture-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CODEX_HOME", tc.home)
			t.Setenv("OPENAI_API_KEY", tc.key)
			if code, _, diagnostic := invoke(f.terminal, args...); code != attentionExit ||
				!strings.Contains(diagnostic, "account_continuity_unverified") {
				t.Fatalf("escalation = %d, %q", code, diagnostic)
			}
		})
	}
	f.terminal.inspect = echoTerminal
	mustInvoke(t, f.terminal, args...)
	if route := mustTask(t, "repair").Route; route == nil || route.InheritedAccountBinding != prior.InheritedAccountBinding {
		t.Fatalf("remediation route binding = %+v", route)
	}
}

func TestRouteRejectsInheritedBindingDriftBeforeLaunch(t *testing.T) {
	f := fixture(t, 3)
	home := writeRouteFixture(t, "", "")
	editRouteFixture(t, func(config string) string {
		return strings.ReplaceAll(config, "account = 'team'\n", "")
	})
	t.Setenv("CODEX_HOME", home)
	plan, err := profile.ResolveRoute(context.Background(), f.repo, f.repo, profile.RouteRequest{Category: "implementation"})
	if err != nil {
		t.Fatal(err)
	}
	next := routeContinuation{}
	selection := chooseRoute(plan, next, "run", "task", f.repo)
	if selection.index < 0 {
		t.Fatalf("no eligible route: %+v", selection.Decisions)
	}
	binding := plan.Candidates[selection.index].InheritedBinding()
	if binding == "" {
		t.Fatal("selection did not capture the inherited binding")
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	dir, cwd, err := runs.PinWorkerDirectory(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	f.terminal.start = func(_, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		t.Fatal("terminal started after inherited account drift")
		return transport.Terminal{}, nil
	}
	task, err := (cli{terminal: f.terminal}).startCandidate("run",
		runs.Reservation{ID: "task", Tree: f.repo, Brief: string(readTestFile(t, f.brief))}, selection, next, "", cwd, dir)
	var result resultError
	if !errors.As(err, &result) || result.code != attentionExit || task.State != "failed" ||
		task.Blocker != "account binding changed before launch" || task.Route.InheritedAccountBinding != binding {
		t.Fatalf("launch = %+v, %v", task, err)
	}
	run, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	decision := run.RouteDecisions[len(run.RouteDecisions)-1]
	if decision.Reason != "account_binding_changed" || decision.Action != "stop" ||
		decision.Evidence.Outcome != runs.AuthPermissionRequired || !decision.Evidence.Confirmed {
		t.Fatalf("route decision = %+v", decision)
	}
}

func TestRouteFollowUpRejectsDuplicateOriginalInstruction(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	writeRouteFixture(t, "on_startup_failure = 'fallback'", "")
	f.terminal.start = func(name, pane, placement, dir, harness string, argv []string) (transport.Terminal, error) {
		if slices.Contains(argv, "first-model") {
			return transport.Terminal{ID: name, Status: "exited"}, nil
		}
		return idleTestWorker(name, pane, placement, dir, harness, argv)
	}
	f.terminal.inspect = sample{state: "idle", seq: "10"}.observe
	sends := 0
	f.terminal.send = func(terminal transport.Terminal, brief string, _ time.Duration) (transport.Terminal, error) {
		if sends == 0 && !strings.Contains(brief, "Routing handoff") {
			t.Error("successor brief has no handoff")
		}
		sends++
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	child := routeSuccessorID("task", "run/task", 2)
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	requireCLIError(t, f.terminal, "identical to the brief of attempt 1", "worker", "send", "run", child, "-next", "2", "-brief", f.brief)
	if sends != 1 || mustTask(t, child).Attempt != 1 {
		t.Fatalf("duplicate instruction changed the attempt or sent another brief, sends %d", sends)
	}
}

func TestFollowUpRejectsDuplicateInstructionWithProfilePrefix(t *testing.T) {
	for _, flag := range []string{"-workflow", "-skill"} {
		t.Run(flag, func(t *testing.T) {
			f := fixture(t, 3)
			f.terminal.start = idleTestWorker
			f.terminal.inspect = sample{state: "idle", seq: "10"}.observe
			sends := 0
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				sends++
				return terminal, nil
			}
			if err := os.WriteFile(f.brief, []byte("Repair"), 0600); err != nil {
				t.Fatal(err)
			}
			mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, flag, "trusted")
			f.terminal.inspect = sample{state: "done", seq: "11"}.observe
			if err := os.WriteFile(f.brief, []byte("  Repair"), 0600); err != nil {
				t.Fatal(err)
			}
			requireCLIError(t, f.terminal, "identical to the brief of attempt 1", "worker", "send", "run", "task", "-next", "2", "-brief", f.brief)
			if sends != 1 || mustTask(t, "task").Attempt != 1 {
				t.Fatalf("duplicate advanced the attempt or sent another brief, sends %d", sends)
			}
		})
	}
}

func TestRouteRateLimitRequiresReconciledSameBinding(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	home := writeRouteFixture(t, "on_rate_limit = 'fallback'", "")
	launches := 0
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		launches++
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	checkWorkerResult(t, f.terminal, attentionExit, "task", "terminal exited",
		"worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	args := []string{"worker", "start", "run", "next", "-replaces", "task", "-brief", f.brief,
		"-cause", "rate_limit_reached", "-because", "quota:provider-confirmation"}
	if code, _, diagnostic := invoke(f.terminal, args...); code != attentionExit ||
		!strings.Contains(diagnostic, "intervention_required") || launches != 1 {
		t.Fatalf("unreconciled quota = %d, %q, launches %d", code, diagnostic, launches)
	}
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")
	prior, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(strings.Replace(string(prior), home, t.TempDir(), 1)), 0600); err != nil {
		t.Fatal(err)
	}
	args = append(args, "-cooldown-until", "2000-01-01T00:00:00Z")
	if code, _, diagnostic := invoke(f.terminal, args...); code != attentionExit ||
		!strings.Contains(diagnostic, "rate_limit_scope_changed") || launches != 1 {
		t.Fatalf("different quota scope = %d, %q, launches %d", code, diagnostic, launches)
	}
	if err := os.WriteFile(cfg, prior, 0600); err != nil {
		t.Fatal(err)
	}
	checkWorkerResult(t, f.terminal, attentionExit, "next", "terminal exited", args...)
	if task := mustTask(t, "next"); task.Route == nil || task.Route.SelectedProfile != "second" ||
		task.Route.Cause != "rate_limit_reached" || task.Route.AttemptsUsed != 2 || launches != 2 {
		t.Fatalf("same-account rate transition = %+v, launches %d", task, launches)
	}
}

func editRouteFixture(t *testing.T, edit func(string) string) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(edit(string(before))), 0600); err != nil {
		t.Fatal(err)
	}
}

func routeCatalog(t *testing.T, slug string) {
	t.Helper()
	bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\n", fmt.Sprintf(`{"models":[{"slug":%q}]}`, slug))
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

func routeVerifiedProcessExit(terminal *terminalAPI) {
	terminal.process = func(string) transport.ProcessIdentity { return testProcess }
	terminal.processGone = func(process transport.ProcessIdentity) (bool, error) {
		return process == testProcess, nil
	}
}

func TestRouteEscalationCannotSkipReaderToWriter(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	writeRouteFixture(t, "on_defect = 'escalate'", `
[profiles.writer]
account = 'team'
sandbox = 'workspace-write'
model = 'writer-model'
[routing.implementation.remediation]
profiles = ['second', 'writer']
on_unavailable = 'fallback'
`)
	editRouteFixture(t, func(config string) string {
		return strings.Replace(config, "'read-only'", "'workspace-write'", 1)
	})
	launches := 0
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		launches++
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	checkWorkerResult(t, f.terminal, attentionExit, "task", "terminal exited",
		"worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	routeCatalog(t, "writer-model")
	code, _, diagnostic := invoke(f.terminal, "worker", "start", "run", "repair",
		"-brief", nextBrief(t, f.brief, 2), "-replaces", "task", "-phase", "remediation",
		"-cause", "confirmed_defect", "-because", "check:defect")
	if code != attentionExit || !strings.Contains(diagnostic, "permission_continuity_unverified") || launches != 1 {
		t.Fatalf("escalation = %d %q, launches %d", code, diagnostic, launches)
	}
	run, err := runs.Load("run")
	if err != nil {
		t.Fatal(err)
	}
	decisions := run.RouteDecisions[len(run.RouteDecisions)-2:]
	if decisions[0].Action != "skip" || decisions[0].Candidate != "second" ||
		decisions[1].Action != "stop" || decisions[1].Candidate != "writer" {
		t.Fatalf("escalation decisions = %+v", decisions)
	}
}

func TestRouteUnverifiedExitKeepsWriterOwnership(t *testing.T) {
	for _, processErr := range []error{nil, errors.New("process check failed")} {
		name := "alive"
		if processErr != nil {
			name = "unverified"
		}
		t.Run(name, func(t *testing.T) {
			f := fixture(t, 3)
			writeRouteFixture(t, "on_startup_failure = 'fallback'", "")
			editRouteFixture(t, func(config string) string {
				return strings.ReplaceAll(config, "'read-only'", "'workspace-write'")
			})
			launches := 0
			f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
				launches++
				return transport.Terminal{ID: name, Status: "exited"}, nil
			}
			f.terminal.process = func(string) transport.ProcessIdentity { return testProcess }
			gone := false
			f.terminal.processGone = func(process transport.ProcessIdentity) (bool, error) {
				if process != testProcess {
					t.Fatalf("checked wrong process: %+v", process)
				}
				if gone {
					return true, nil
				}
				return false, processErr
			}
			checkWorkerResult(t, f.terminal, attentionExit, "task", "",
				"worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
			if task := mustTask(t, "task"); task.State != "uncertain" {
				t.Fatalf("unverified exit released ownership: %+v", task)
			}
			run, err := runs.Load("run")
			if err != nil {
				t.Fatal(err)
			}
			last := run.RouteDecisions[len(run.RouteDecisions)-1]
			if last.Action != "stop" || last.Evidence.Outcome != runs.UncertainExecution {
				t.Fatalf("unverified exit decision = %+v", last)
			}
			f.terminal.inspect = sample{status: "exited"}.observe
			mustInvoke(t, f.terminal, "resume", "run")
			if task := mustTask(t, "task"); task.State != "uncertain" {
				t.Fatalf("resume released ownership before exit verification: %+v", task)
			}
			args := []string{"worker", "start", "run", "other", "-brief", f.brief}
			if code, _, diagnostic := invoke(f.terminal, args...); code != 1 ||
				!strings.Contains(diagnostic, "task") || launches != 1 {
				t.Fatalf("competing writer = %d %q, launches %d", code, diagnostic, launches)
			}
			gone = true
			mustInvoke(t, f.terminal, "resume", "run")
			if task := mustTask(t, "task"); task.State != "failed" {
				t.Fatalf("verified exit still holds ownership: %+v", task)
			}
		})
	}
}

func TestRouteReplacementDoesNotSubstituteUnconfirmedBrief(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	writeRouteFixture(t, "on_unavailable = 'fallback'", "")
	editRouteFixture(t, func(config string) string {
		return strings.Replace(config, "max_attempts = 2", "max_attempts = 3", 1)
	})
	routeCatalog(t, "first-model")
	f.terminal.start = idleTestWorker
	f.terminal.inspect = echoTerminal
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, errors.New("interrupted submission")
	}
	checkWorkerResult(t, f.terminal, attentionExit, "task", "submission is unconfirmed",
		"worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	f.terminal.inspect = sample{status: "exited"}.observe
	mustInvoke(t, f.terminal, "worker", "retire", "run", "task", "-reason", "worker stopped")
	routeCatalog(t, "second-model")
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		t.Error("automatically substituted the unconfirmed brief")
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	code, _, diagnostic := invoke(f.terminal, "worker", "start", "run", "next", "-replaces", "task", "-brief", f.brief)
	if code != attentionExit || !strings.Contains(diagnostic, "unconfirmed_delivery") {
		t.Fatalf("replacement = %d %q", code, diagnostic)
	}
	routeCatalog(t, "first-model")
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	checkWorkerResult(t, f.terminal, attentionExit, "next", "terminal exited",
		"worker", "start", "run", "next", "-replaces", "task", "-brief", f.brief)
	stopped := mustTask(t, "next")
	digest := stopped.InstructionDigest()
	if !stopped.Route.UnconfirmedBriefDigests[digest] {
		t.Fatal("stopped replacement lost the original instruction's unconfirmed delivery")
	}
	routeCatalog(t, "second-model")
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		t.Error("automatically substituted an ancestor's unconfirmed brief")
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	code, _, diagnostic = invoke(f.terminal, "worker", "start", "run", "last", "-replaces", "next", "-brief", f.brief)
	if code != attentionExit || !strings.Contains(diagnostic, "unconfirmed_delivery") {
		t.Fatalf("descendant replacement = %d %q", code, diagnostic)
	}
	// A replacement saved before delivery tracking must recover the same restriction.
	if _, err := runs.Update("run", func(run *runs.Run) error {
		run.Tasks["next"].Route.UnconfirmedBriefDigests = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	code, _, diagnostic = invoke(f.terminal, "worker", "start", "run", "last", "-replaces", "next", "-brief", f.brief)
	if code != attentionExit || !strings.Contains(diagnostic, "unconfirmed_delivery") {
		t.Fatalf("legacy descendant replacement = %d %q", code, diagnostic)
	}
	requireCLIError(t, f.terminal, "unresolved original instruction", "worker", "start", "run", "last",
		"-replaces", "next", "-brief", nextBrief(t, f.brief, 2), "-reconcile-delivery", "check:delivery")
	f.terminal.start = func(name, _, _, _, _ string, argv []string) (transport.Terminal, error) {
		if !slices.Contains(argv, "second-model") {
			t.Error("reconciled replacement did not select the available profile")
		}
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	checkWorkerResult(t, f.terminal, attentionExit, "last", "terminal exited",
		"worker", "start", "run", "last", "-replaces", "next", "-brief", f.brief, "-reconcile-delivery", "check:delivery")
	if task := mustTask(t, "last"); task.Route.UnconfirmedBriefDigests == nil || task.Route.UnconfirmedBriefDigests[digest] ||
		task.Route.DeliveryReconciliation != "check:delivery" {
		t.Fatalf("reconciliation was not saved: %+v", task.Route)
	}
}

func TestRouteReplacementRejectsUnidentifiedLegacyFollowUp(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	writeRouteFixture(t, "on_unavailable = 'fallback'", "")
	routeCatalog(t, "first-model")
	f.terminal.start = idleTestWorker
	f.terminal.inspect = sample{state: "idle", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, errors.New("interrupted submission")
	}
	followUp := nextBrief(t, f.brief, 2)
	checkWorkerResult(t, f.terminal, attentionExit, "task", "submission is unconfirmed",
		"worker", "send", "run", "task", "-next", "2", "-brief", followUp)
	if _, err := runs.Update("run", func(run *runs.Run) error {
		route := run.Tasks["task"].Route
		route.AttemptBriefDigests = nil
		route.UnconfirmedBriefDigests = nil
		route.ReservedBriefDigest = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.terminal.inspect = sample{status: "exited"}.observe
	mustInvoke(t, f.terminal, "worker", "retire", "run", "task", "-reason", "worker stopped")
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		t.Error("launched a replacement without identifying the unconfirmed instruction")
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	requireCLIError(t, f.terminal, "cannot identify unconfirmed delivery instruction", "worker", "start", "run", "next",
		"-replaces", "task", "-brief", followUp)
}

func TestRouteContradictoryExitWithoutProcessIdentity(t *testing.T) {
	f := fixture(t, 3)
	writeRouteFixture(t, "on_startup_failure = 'fallback'", "")
	editRouteFixture(t, func(config string) string {
		return strings.ReplaceAll(config, "'read-only'", "'workspace-write'")
	})
	path := cmuxSendFixture(t, f, 0)
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script = []byte(strings.Replace(string(script), `"harness":"codex","status":"idle"`, `"harness":"codex","status":"ended"`, 1))
	if err := os.WriteFile(path, script, 0700); err != nil {
		t.Fatal(err)
	}
	f.terminal.start, f.terminal.inspect = transport.Start, transport.Inspect
	f.terminal.process = transport.TerminalProcess
	checkWorkerResult(t, f.terminal, attentionExit, "task", "",
		"worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	for _, resume := range []bool{false, true} {
		if resume {
			mustInvoke(t, f.terminal, "resume", "run")
		}
		run, err := runs.Load("run")
		if err != nil {
			t.Fatal(err)
		}
		if task := run.Tasks["task"]; task.State != "uncertain" || len(run.Tasks) != 1 ||
			run.RouteDecisions[len(run.RouteDecisions)-1].Evidence.Outcome != runs.UncertainExecution {
			t.Fatalf("contradictory exit released ownership or authorized fallback: %+v", run)
		}
	}
	requireCLIError(t, f.terminal, "task", "worker", "start", "run", "other", "-brief", f.brief)
}

func TestRouteSingletonEscalationEnforcesRoutedTrust(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	writeRouteFixture(t, "on_defect = 'escalate'\nescalate_to = 'mechanical'", "")
	editRouteFixture(t, func(config string) string {
		config = strings.Replace(config, "max_attempts = 2", "max_attempts = 3", 1)
		return strings.Replace(config, "[categories]", "[categories]\nmechanical = 'second'", 1)
	})
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	checkWorkerResult(t, f.terminal, attentionExit, "task", "terminal exited",
		"worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	project := filepath.Join(f.repo, ".koryphos.toml")
	override := []byte("[profiles.second]\nworkflow = 'project'\n")
	if err := os.WriteFile(project, override, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"worker", "start", "run", "repair", "-brief", nextBrief(t, f.brief, 2),
		"-replaces", "task", "-phase", "remediation", "-cause", "confirmed_defect", "-because", "check:defect"}
	if code, _, diagnostic := invoke(f.terminal, args...); code != 1 ||
		!strings.Contains(diagnostic, "trusted routed setting") {
		t.Fatalf("singleton escalation = %d %q", code, diagnostic)
	}
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	checkWorkerResult(t, f.terminal, attentionExit, "repair", "terminal exited", args...)
	if task := mustTask(t, "repair"); task.Route == nil || task.Route.Category != "mechanical" ||
		task.Route.Phase != "remediation" || task.Route.SelectedProfile != "second" {
		t.Fatalf("singleton escalation chose the wrong destination: %+v", task.Route)
	}
	if err := os.WriteFile(project, override, 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, diagnostic := invoke(f.terminal, "worker", "start", "run", "descendant", "-brief", f.brief,
		"-replaces", "repair"); code != 1 || !strings.Contains(diagnostic, "trusted routed setting") {
		t.Fatalf("singleton descendant = %d %q", code, diagnostic)
	}
}

func TestRouteTokenBindsUnverifiableAccountHome(t *testing.T) {
	f := fixture(t, 3)
	home := writeRouteFixture(t, "on_unavailable = 'fallback'", "")
	t.Setenv("OPENAI_BASE_URL", "https://provider.invalid")
	routeCatalog(t, "first-model")
	preview := readRoutePreview(t, f.terminal, "profiles", "route", "-category", "implementation")
	if preview.Route.Token == "" {
		t.Fatalf("missing preview token: %+v", preview)
	}
	other := t.TempDir()
	editRouteFixture(t, func(config string) string { return strings.Replace(config, home, other, 1) })
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		t.Error("stale token launched with a different account home")
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	code, output, diagnostic := invoke(f.terminal, "worker", "start", "run", "task", "-brief", f.brief,
		"-category", "implementation", "-route-token", preview.Route.Token)
	if code != 1 || !strings.Contains(diagnostic, "route decision changed") ||
		strings.Contains(output+diagnostic, home) || strings.Contains(output+diagnostic, other) {
		t.Fatalf("stale token = %d, %s, %q", code, output, diagnostic)
	}
	routeCatalog(t, "second-model")
	code, output, diagnostic = invoke(f.terminal, "profiles", "route", "-category", "implementation")
	if code != 0 || !strings.Contains(output, "account_continuity_unverified") ||
		strings.Contains(output+diagnostic, other) {
		t.Fatalf("unverified continuity = %d, %s, %q", code, output, diagnostic)
	}
}

func TestRouteTokenBindsInheritedHomeSymlinks(t *testing.T) {
	for _, inherited := range []bool{true, false} {
		name := "default"
		if inherited {
			name = "CODEX_HOME"
		}
		t.Run(name, func(t *testing.T) {
			f := fixture(t, 3)
			routeVerifiedProcessExit(&f.terminal)
			writeRouteFixture(t, "on_unavailable = 'fallback'", "")
			editRouteFixture(t, func(config string) string {
				return strings.ReplaceAll(config, "account = 'team'\n", "")
			})
			routeCatalog(t, "first-model")
			link := filepath.Join(os.Getenv("HOME"), ".codex")
			t.Setenv("CODEX_HOME", "")
			if inherited {
				link = filepath.Join(os.Getenv("HOME"), "inherited-home")
				t.Setenv("CODEX_HOME", link)
			}
			retarget := func(home string) {
				if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if err := os.Symlink(home, link); err != nil {
					t.Fatal(err)
				}
			}
			home := t.TempDir()
			canonical, err := filepath.EvalSymlinks(home)
			if err != nil {
				t.Fatal(err)
			}
			retarget(home)
			preview := readRoutePreview(t, f.terminal, "profiles", "route", "-category", "implementation")
			retarget(t.TempDir())
			f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
				t.Error("stale token launched with a different inherited account home")
				return transport.Terminal{ID: name, Status: "exited"}, nil
			}
			requireCLIError(t, f.terminal, "route decision changed", "worker", "start", "run", "task",
				"-brief", f.brief, "-category", "implementation", "-route-token", preview.Route.Token)

			retarget(home)
			other := t.TempDir()
			t.Setenv("ROUTE_TEST_HOME_LINK", link)
			t.Setenv("ROUTE_TEST_OTHER_HOME", other)
			t.Setenv("ROUTE_TEST_FIRST_PROBE", filepath.Join(t.TempDir(), "probed"))
			bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
			script := `#!/bin/sh
set -e
if [ -f "$ROUTE_TEST_FIRST_PROBE" ]; then
    /bin/rm "$ROUTE_TEST_HOME_LINK"
    /bin/ln -s "$ROUTE_TEST_OTHER_HOME" "$ROUTE_TEST_HOME_LINK"
else
    : > "$ROUTE_TEST_FIRST_PROBE"
fi
printf '%s\n' '{"models":[{"slug":"first-model"}]}'
`
			if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			f.terminal.start = func(name, _, _, _, _ string, argv []string) (transport.Terminal, error) {
				target, err := os.Readlink(link)
				if err != nil || target != other || !slices.Contains(argv, "CODEX_HOME="+canonical) {
					t.Errorf("launch did not pin the preflight home after retarget: %v, %q, %v", argv, target, err)
				}
				return transport.Terminal{ID: name, Status: "exited"}, nil
			}
			checkWorkerResult(t, f.terminal, attentionExit, "task", "terminal exited", "worker", "start", "run", "task",
				"-brief", f.brief, "-category", "implementation", "-route-token", preview.Route.Token)

			routeCatalog(t, "second-model")
			next := readRoutePreview(t, f.terminal, "profiles", "route", "-category", "implementation")
			if len(next.Route.Decisions) != 2 || next.Route.Decisions[1].Reason != "account_continuity_unverified" {
				t.Fatalf("inherited home authorized substitution: %+v", next.Route)
			}
		})
	}
}

func TestRouteEscalationRequiresNewBriefAfterFollowUp(t *testing.T) {
	f := fixture(t, 3)
	routeVerifiedProcessExit(&f.terminal)
	writeRouteFixture(t, "on_defect = 'escalate'\nescalate_to = 'remediation'", "")
	editRouteFixture(t, func(config string) string {
		return strings.Replace(config, "[profiles.first]", "[profiles.first]\nworkflow = 'trusted'", 1)
	})
	f.terminal.start = idleTestWorker
	f.terminal.inspect = sample{state: "idle", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", f.brief, "-category", "implementation")
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	followUp := f.brief + "-2"
	if err := os.WriteFile(followUp, []byte("Repair"), 0600); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, f.terminal, "worker", "send", "run", "task", "-next", "2", "-brief", followUp)
	f.terminal.inspect = sample{status: "exited"}.observe
	mustInvoke(t, f.terminal, "worker", "retire", "run", "task", "-reason", "worker stopped")
	args := []string{"worker", "start", "run", "repair", "-replaces", "task", "-phase", "remediation",
		"-cause", "confirmed_defect", "-because", "check:defect", "-brief"}
	if code, _, diagnostic := invoke(f.terminal, append(slices.Clone(args), followUp)...); code != 1 ||
		!strings.Contains(diagnostic, "requires a new bounded brief") {
		t.Fatalf("repeated current brief = %d %q", code, diagnostic)
	}
	if _, err := runs.Update("run", func(run *runs.Run) error {
		run.Tasks["task"].Route.AttemptBriefDigests = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(followUp, []byte("  Repair"), 0600); err != nil {
		t.Fatal(err)
	}
	requireCLIError(t, f.terminal, "this transition requires a new bounded brief", append(slices.Clone(args), followUp)...)
	if err := os.WriteFile(followUp, []byte("Repair finding 14 with new guard"), 0600); err != nil {
		t.Fatal(err)
	}
	f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
		return transport.Terminal{ID: name, Status: "exited"}, nil
	}
	checkWorkerResult(t, f.terminal, attentionExit, "repair", "terminal exited", append(args, followUp)...)
}
