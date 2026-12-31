package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
		return transport.Terminal{Name: name, ID: "recovered", Status: "idle", State: "idle"}, nil
	}
	f.terminal.inspect = echoTerminal
	mustInvoke(t, f.terminal, "resume", "run")
	if task := mustTask(t, "repair"); task.State != "active" || task.Route.LaunchClaimID != "run/repair" ||
		!strings.Contains(string(task.Terminal), "recovered") || launches != 1 {
		t.Fatalf("claim recovery = %+v, spawned %d", task, launches)
	}
}

func TestRouteRateLimitRequiresReconciledSameBinding(t *testing.T) {
	f := fixture(t, 3)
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
