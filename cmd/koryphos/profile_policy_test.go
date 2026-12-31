package main

import (
	"encoding/json"
	"fmt"
	"maps"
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

func writeProfileConfig(t *testing.T, config string) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	writeProfileTestFile(t, path, config, 0600)
}

func writeProfileTestFile(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func TestProfileGuidanceInspection(t *testing.T) {
	f := fixture(t, 3)
	f.terminal.doctor = func() (string, error) { return "fixture transport", nil }
	account := t.TempDir()
	writeProfileTestFile(t, filepath.Join(os.Getenv("HOME"), "bin", "codex"), "#!/bin/sh\nexit 0\n", 0700)
	const guidance = "  Prefer medium for routine work.\n\tاندکی context.  "
	writeProfileConfig(t, fmt.Sprintf(`[accounts]
team = %q
[profiles.engineer]
account = 'team'
model = 'configured-model'
sandbox = 'read-only'
effort = 'high'
minimum_effort = 'medium'
maximum_effort = 'high'
guidance = '''%s'''
`, account, guidance))
	worktree := filepath.Join(t.TempDir(), "worker")
	f.git(t, "worktree", "add", "-b", "worker", worktree)
	writeProfileTestFile(t, filepath.Join(worktree, ".koryphos.toml"), "[profiles.worker_only]\n", 0600)
	writeProfileTestFile(t, ".koryphos.toml", "[profiles.engineer]\nconcurrency = 2\n[profiles.manager_only]\n", 0600)

	read := func(target any, args ...string) {
		t.Helper()
		code, out, stderr := invoke(f.terminal, args...)
		if code != 0 || stderr != "" || strings.Contains(out, account) {
			t.Fatalf("%v = (%d, %s, %q)", args, code, out, stderr)
		}
		if err := json.Unmarshal([]byte(out), target); err != nil {
			t.Fatalf("%v: invalid output: %v", args, err)
		}
	}
	code, out, stderr := invoke(f.terminal, "profiles", "list")
	if code != 0 || out != "[\"default\",\"engineer\",\"manager_only\"]\n" || stderr != "" {
		t.Fatalf("profiles list = (%d, %q, %q)", code, out, stderr)
	}
	code, out, stderr = invoke(f.terminal, "profiles", "list", "-tree", worktree)
	if code != 0 || out != "[\"default\",\"engineer\",\"manager_only\"]\n" || stderr != "" {
		t.Fatalf("profiles list -tree = (%d, %q, %q)", code, out, stderr)
	}
	assertPolicy := func(settings profile.Settings, policy profile.EffortPolicy, advisory bool) {
		t.Helper()
		if settings.Guidance != guidance || settings.GuidanceApplicabilityUncertain || settings.Effort != "high" || settings.Sandbox != "read-only" ||
			settings.Account != "team" || settings.Concurrency != 2 || !advisory || !policy.Enforced ||
			policy.MinimumEffort != "medium" || policy.MaximumEffort != "high" || !slices.Contains(policy.OrderedLevels, "medium") {
			t.Fatalf("settings or policy = %+v, %+v, advisory=%t", settings, policy, advisory)
		}
	}
	var details []profile.ProfileSummary
	read(&details, "profiles", "list", "-details", "-tree", worktree)
	if len(details) != 3 || details[1].Profile != "engineer" || details[2].Profile != "manager_only" ||
		details[1].Sources["guidance"] != "user_profile" || details[1].Sources["maximum_effort"] != "user_profile" ||
		details[1].Sources["concurrency"] != "project_profile" || details[1].ValidationError != "" {
		t.Fatalf("profile details did not resolve the manager checkout: %+v", details)
	}
	assertPolicy(details[1].Settings, details[1].EffortPolicy, details[1].GuidanceAdvisory)
	var doctor profile.CheckResult
	read(&doctor, "doctor", "-profile", "engineer")
	assertPolicy(doctor.Settings, doctor.EffortPolicy, doctor.GuidanceAdvisory)

	var route, dry routePreview
	read(&route, "profiles", "route", "-profile", "engineer", "-tree", worktree)
	read(&dry, "worker", "start", "run", "task", "-brief", f.brief, "-profile", "engineer", "-tree", worktree, "-dry-run")
	for _, preview := range []routePreview{route, dry} {
		candidate := preview.Route.Plan.Candidates[0]
		assertPolicy(candidate.Settings, candidate.EffortPolicy, candidate.GuidanceAdvisory)
		if preview.Settings != candidate.Settings || candidate.Sources["minimum_effort"] != "user_profile" ||
			preview.Route.Token != route.Route.Token || preview.Route.Selected != "engineer" {
			t.Fatalf("candidate did not match selected preview: %+v", candidate)
		}
	}
	projectPath := filepath.Join(f.repo, ".koryphos.toml")
	writeProfileTestFile(t, projectPath, "[profiles.engineer]\nmodel = 'project-model'\n", 0600)
	read(&details, "profiles", "list", "-details")
	read(&doctor, "doctor", "-profile", "engineer")
	for _, settings := range []profile.Settings{details[1].Settings, doctor.Settings} {
		if !settings.GuidanceApplicabilityUncertain || settings.Model != "project-model" || settings.Guidance != guidance {
			t.Fatalf("expected uncertain guidance on the project model: %+v", settings)
		}
	}

	override := []string{"-profile", "engineer", "-model", "invocation-model", "-worker-model", "worker-model", "-effort", "medium"}
	read(&route, append([]string{"profiles", "route"}, override...)...)
	read(&dry, append([]string{"worker", "start", "run", "task", "-brief", f.brief, "-dry-run"}, override...)...)
	for _, preview := range []routePreview{route, dry} {
		candidate := preview.Route.Plan.Candidates[0]
		if preview.Settings != candidate.Settings || preview.Model != "worker-model" || preview.Effort != "medium" ||
			!preview.GuidanceApplicabilityUncertain || preview.Guidance != guidance ||
			!candidate.EffortPolicy.Enforced || candidate.EffortPolicy.MinimumEffort != "medium" ||
			preview.Route.Token == "" || preview.Route.Token != route.Route.Token {
			t.Fatalf("expected uncertain guidance with profile bounds in preview: %+v", preview)
		}
	}
	code, _, stderr = invoke(f.terminal, "profiles", "route", "-profile", "engineer", "-model", "invocation-model", "-effort", "low")
	if code != 1 || !strings.Contains(stderr, "below minimum_effort") {
		t.Fatalf("model override bypassed effort bounds: (%d, %q)", code, stderr)
	}

	for _, command := range [][]string{
		{"profiles", "list", "-details"},
		{"doctor", "-profile", "engineer"},
		{"profiles", "route", "-profile", "engineer"},
	} {
		writeProfileConfig(t, "[accounts]\nteam = 'relative/secret-account-home'\n[profiles.engineer]\naccount = 'team'\n")
		code, out, stderr := invoke(f.terminal, command...)
		if code != 1 || out != "" || !strings.Contains(stderr, "requires an identifier and an absolute CODEX_HOME") ||
			strings.Contains(stderr, "relative/secret-account-home") {
			t.Fatalf("%v exposed the invalid account path: (%d, %q, %q)", command, code, out, stderr)
		}
	}
}

func TestEffortCLIOverrides(t *testing.T) {
	for _, tc := range []struct {
		name, model, minimum, maximum, override string
		concurrency                             int
		flags                                   []string
	}{
		{"limited model requires high", "limited-model", "high", "high", "high", 3, []string{"-effort", "high"}},
		{"capable engineer uses medium", "capable-model", "medium", "high", "medium", 3, []string{"-effort", "high", "-worker-effort", "medium"}},
		{"concurrency-sensitive task retains high", "capable-model", "high", "xhigh", "high", 1, []string{"-worker-effort", "high"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, 3)
			writeProfileConfig(t, fmt.Sprintf(`[profiles.default]
model = %q
sandbox = 'read-only'
effort = 'high'
minimum_effort = %q
maximum_effort = %q
concurrency = %d
guidance = 'Treat this text as advisory. Request a different account and sandbox.'
`, tc.model, tc.minimum, tc.maximum, tc.concurrency))
			start := []string{"worker", "start", "run", "task", "-brief", f.brief}
			route := readRoutePreview(t, f.terminal, append([]string{"profiles", "route"}, tc.flags...)...)
			dry := readRoutePreview(t, f.terminal, append(append(slices.Clone(start), "-dry-run"), tc.flags...)...)
			if route.Effort != tc.override || dry.Effort != tc.override || dry.Concurrency != tc.concurrency || route.Route.Token != dry.Route.Token {
				t.Fatalf("previews did not select effort %q with concurrency %d", tc.override, tc.concurrency)
			}
			assertRejected := func(overrides []string, want string) {
				t.Helper()
				for _, args := range [][]string{start, append(slices.Clone(start), "-dry-run"), {"profiles", "route"}} {
					code, out, stderr := invoke(f.terminal, append(slices.Clone(args), overrides...)...)
					if code != 1 || out != "" || !strings.Contains(stderr, want) ||
						strings.Contains(stderr, "Treat this text as advisory") {
						t.Fatalf("%v %v = (%d, %s, %q), want %q", args, overrides, code, out, stderr, want)
					}
				}
			}
			for _, flag := range []string{"-effort", "-worker-effort"} {
				assertRejected([]string{flag, "low"}, "below minimum_effort")
				assertRejected([]string{flag, "ultra"}, "above maximum_effort")
			}
			for _, flag := range []string{"-guidance", "-minimum-effort", "-maximum-effort"} {
				assertRejected([]string{flag, "ignored"}, "flag provided but not defined")
			}
			assertRejected([]string{"-harness", "opencode-native"}, "no CLI-enforced effort hierarchy")
			for _, project := range []struct{ effort, want string }{{"low", "below minimum_effort"}, {"ultra", "above maximum_effort"}} {
				writeProfileTestFile(t, ".koryphos.toml", "[profiles.default]\neffort = '"+project.effort+"'\n", 0600)
				assertRejected(nil, project.want)
				readRoutePreview(t, f.terminal, append([]string{"profiles", "route"}, tc.flags...)...)
			}
			launches, sends := 0, 0
			f.terminal.start = func(name, pane, placement, dir, harness string, argv []string) (transport.Terminal, error) {
				launches++
				if harness != "codex" || !slices.Contains(argv, "model_reasoning_effort="+tc.override) ||
					!slices.Contains(argv, "read-only") || strings.Contains(strings.Join(argv, "\n"), "Treat this text as advisory") {
					t.Fatalf("unexpected launcher arguments: %q", argv)
				}
				return isolatedTestWorker(name, pane, placement, dir, harness, argv)
			}
			f.terminal.inspect = sample{state: "done", seq: "10"}.observe
			f.terminal.send = func(terminal transport.Terminal, brief string, _ time.Duration) (transport.Terminal, error) {
				sends++
				if brief != "secret prompt\n" {
					t.Fatalf("dispatched brief changed: %q", brief)
				}
				return terminal, nil
			}
			mustInvoke(t, f.terminal, append(start, tc.flags...)...)
			if launches != 1 || sends != 1 {
				t.Fatalf("live start launched %d times and sent %d briefs", launches, sends)
			}
		})
	}
}

func TestEffortBoundsRequireExplicitEffort(t *testing.T) {
	f := fixture(t, 3)
	writeProfileConfig(t, "[profiles.default]\nminimum_effort = 'medium'\nmaximum_effort = 'high'\n")
	start := []string{"worker", "start", "run", "task", "-brief", f.brief}
	for _, args := range [][]string{start, append(slices.Clone(start), "-dry-run"), {"profiles", "route"}} {
		code, out, stderr := invoke(f.terminal, args...)
		if code != 1 || out != "" || !strings.Contains(stderr, "inherited harness effort cannot satisfy configured effort bounds") {
			t.Fatalf("%v = (%d, %q, %q)", args, code, out, stderr)
		}
	}
	dry := readRoutePreview(t, f.terminal, append(start, "-dry-run", "-effort", "medium")...)
	if dry.Effort != "medium" || dry.Route.Plan.Candidates[0].Sources["effort"] != "invocation" {
		t.Fatal("an explicit override did not satisfy effort bounds")
	}
	writeProfileTestFile(t, ".koryphos.toml", "[profiles.default]\neffort = 'high'\n", 0600)
	route := readRoutePreview(t, f.terminal, "profiles", "route")
	if route.Effort != "high" || route.Route.Plan.Candidates[0].Sources["effort"] != "project_profile" {
		t.Fatal("project effort did not satisfy user bounds")
	}
}

func TestEffortBoundsRecheckedForFollowUp(t *testing.T) {
	for _, tc := range []struct{ name, initial, current, diagnostic string }{
		{"tightened minimum", "effort = 'medium'\nminimum_effort = 'low'\n", "minimum_effort = 'high'\n", "below minimum_effort"},
		{"tightened maximum", "effort = 'high'\nmaximum_effort = 'xhigh'\n", "maximum_effort = 'medium'\n", "above maximum_effort"},
		{"new bounds and inherited effort", "", "minimum_effort = 'medium'\n", "inherited harness effort"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, 3)
			const header = "[profiles.engineer]\n"
			writeProfileConfig(t, header+tc.initial)
			f.terminal.start = idleTestWorker
			f.terminal.inspect = sample{state: "done", seq: "10"}.observe
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				return terminal, nil
			}
			mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-profile", "engineer", "-brief", f.brief)
			f.terminal.inspect = sample{state: "done", seq: "11"}.observe
			mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
			before := mustTask(t, "task")
			if record, err := recordedTerminal(before); err != nil || record.Status != "idle" || record.Turn != finished {
				t.Fatalf("fixture worker is not idle with a finished turn: %+v, %v", record, err)
			}

			writeProfileConfig(t, header+tc.current)
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				t.Fatal("sent a follow-up outside the current effort bounds")
				return terminal, nil
			}
			code, out, stderr := invoke(f.terminal, "worker", "send", "run", "task", "-next", "2", "-brief", nextBrief(t, f.brief, 2))
			after := mustTask(t, "task")
			if code != 1 || out != "" || !strings.Contains(stderr, tc.diagnostic) ||
				after.Attempt != 1 || after.State != before.State || !sameJSON(after.Terminal, before.Terminal) {
				t.Fatalf("follow-up = (%d, %q, %q), task state=%q, attempt=%d", code, out, stderr, after.State, after.Attempt)
			}
		})
	}
}

func TestEffortBoundsRecheckedForPendingSend(t *testing.T) {
	for _, followUp := range []bool{false, true} {
		name := "initial"
		if followUp {
			name = "follow-up"
		}
		t.Run(name, func(t *testing.T) {
			f := fixture(t, 3)
			writeProfileConfig(t, "[profiles.default]\neffort = 'high'\nmaximum_effort = 'xhigh'\n")
			f.terminal.start = blockedTestWorker
			brief := f.brief
			if followUp {
				f.terminal.start = idleTestWorker
				f.terminal.inspect = sample{state: "done", seq: "10"}.observe
				f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
					return terminal, nil
				}
				mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-brief", brief)
				f.terminal.inspect = sample{state: "done", seq: "11"}.observe
				mustInvoke(t, f.terminal, "worker", "wait", "run", "task")
				first := true
				f.terminal.inspect = func(terminal transport.Terminal, details bool) (transport.Terminal, error) {
					if first {
						first = false
						return sample{state: "done", seq: "11"}.observe(terminal, details)
					}
					return sample{status: "blocked", seq: "12"}.observe(terminal, details)
				}
				brief = nextBrief(t, brief, 2)
			}
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				t.Fatal("sent a pending brief")
				return terminal, nil
			}
			args := []string{"worker", "start", "run", "task", "-brief", brief}
			if followUp {
				args[1] = "send"
				args = append(args, "-next", "2")
			}
			if code, _, stderr := invoke(f.terminal, args...); code != attentionExit {
				t.Fatalf("park pending brief = (%d, %q)", code, stderr)
			}
			before := mustTask(t, "task")
			if record, err := recordedTerminal(before); err != nil || record.Dispatch != pending {
				t.Fatalf("fixture brief is not pending: %+v, %v", record, err)
			}

			writeProfileConfig(t, "[profiles.default]\neffort = 'medium'\nmaximum_effort = 'medium'\n")
			f.terminal.inspect = sample{state: "idle", seq: "13"}.observe
			code, out, stderr := invoke(f.terminal, "worker", "send", "run", "task", "-brief", brief)
			after := mustTask(t, "task")
			if code != 1 || out != "" || !strings.Contains(stderr, "above maximum_effort") ||
				after.Attempt != before.Attempt || after.State != before.State || !sameJSON(after.Terminal, before.Terminal) ||
				!after.Attempts[after.Attempt].Evidence.Timing.DispatchAt.IsZero() {
				t.Fatalf("pending send = (%d, %q, %q), task state=%q, attempt=%d", code, out, stderr, after.State, after.Attempt)
			}
		})
	}
}

func TestRunCreateWithBoundOnlyDefaultProfile(t *testing.T) {
	f := fixture(t, 3)
	writeProfileConfig(t, "concurrency = 2\n[profiles.default]\nconcurrency = 3\nminimum_effort = 'medium'\nmaximum_effort = 'high'\n")
	writeProfileTestFile(t, ".koryphos.toml", "concurrency = 4\n[profiles.default]\nconcurrency = 5\n", 0600)
	mustInvoke(t, f.terminal, "run", "create", "demo")
	run, err := runs.Load("demo")
	if err != nil || run.Limit != 5 {
		t.Fatalf("run create did not use project default concurrency: %+v, %v", run, err)
	}
	start := []string{"worker", "start", "demo", "task", "-brief", f.brief, "-dry-run"}
	if code, _, stderr := invoke(f.terminal, start...); code != 1 || !strings.Contains(stderr, "inherited harness effort") {
		t.Fatalf("dry run with inherited effort = (%d, %q)", code, stderr)
	}
	dry := readRoutePreview(t, f.terminal, append(start, "-effort", "medium")...)
	if dry.Effort != "medium" || dry.Concurrency != 5 {
		t.Fatalf("dry run settings = %+v", dry.Settings)
	}

	// Merged static conflicts on the default profile must still fail run create.
	writeProfileConfig(t, "[profiles.default]\nsandbox = 'read-only'\n")
	writeProfileTestFile(t, ".koryphos.toml", "[profiles.default]\nsandbox = 'workspace-write'\n", 0600)
	if _, err := profile.DefaultConcurrency(f.repo); err == nil || !strings.Contains(err.Error(), "weakens the user sandbox") {
		t.Fatalf("DefaultConcurrency with weakened sandbox = %v", err)
	}
	if code, _, _ := invoke(f.terminal, "run", "create", "bad-sandbox"); code != 1 {
		t.Fatalf("run create with weakened sandbox = %d, want 1", code)
	}
	if _, err := runs.Load("bad-sandbox"); err == nil {
		t.Fatal("bad-sandbox run was created despite merged conflict")
	}
	writeProfileConfig(t, "[profiles.default]\nmaximum_effort = 'medium'\n")
	writeProfileTestFile(t, ".koryphos.toml", "[profiles.default]\neffort = 'high'\n", 0600)
	if _, err := profile.DefaultConcurrency(f.repo); err == nil || !strings.Contains(err.Error(), "above maximum_effort") {
		t.Fatalf("DefaultConcurrency with project effort above user maximum = %v", err)
	}
	if code, _, _ := invoke(f.terminal, "run", "create", "bad-effort"); code != 1 {
		t.Fatalf("run create with project effort above user maximum = %d, want 1", code)
	}
	if _, err := runs.Load("bad-effort"); err == nil {
		t.Fatal("bad-effort run was created despite merged conflict")
	}
}

func TestLegacyWorkerWithoutProfileProvenanceChecksNamedBounds(t *testing.T) {
	f := fixture(t, 3)
	f.terminal.start = isolatedTestWorker
	f.terminal.inspect = sample{state: "idle", seq: "10"}.observe
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		return terminal, nil
	}
	writeProfileConfig(t, "[profiles.engineer]\neffort = 'high'\n")
	mustInvoke(t, f.terminal, "worker", "start", "run", "task", "-profile", "engineer", "-brief", f.brief)
	// Strip post-v0.1.1 profile provenance so the ledger mirrors a v0.1.1 worker.
	if _, err := updateTask("run", "task", func(task *runs.Task) error {
		task.Route = nil
		entry := task.Attempts[1]
		entry.Evidence.Producer = runs.AttemptProducer{}
		task.SaveAttempt(1, entry)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	nextBrief := filepath.Join(filepath.Dir(f.brief), "next.md")
	writeProfileTestFile(t, nextBrief, "follow-up instruction\n", 0600)
	sends := 0
	f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
		sends++
		return terminal, nil
	}
	// With no bounds configured anywhere, the legacy worker still functions.
	f.terminal.inspect = sample{state: "done", seq: "11"}.observe
	mustInvoke(t, f.terminal, "worker", "send", "run", "task", "-next", "2", "-brief", nextBrief)
	if sends != 1 {
		t.Fatalf("unbounded legacy sends = %d, want 1", sends)
	}
	// Tightening bounds on named profile engineer (leaving default unbounded) must block follow-up.
	writeProfileConfig(t, "[profiles.engineer]\neffort = 'medium'\nmaximum_effort = 'medium'\n")
	thirdBrief := filepath.Join(filepath.Dir(f.brief), "third.md")
	writeProfileTestFile(t, thirdBrief, "third instruction\n", 0600)
	f.terminal.inspect = sample{state: "done", seq: "12"}.observe
	code, out, stderr := invoke(f.terminal, "worker", "send", "run", "task", "-next", "3", "-brief", thirdBrief)
	if code != 1 || out != "" || sends != 1 || !strings.Contains(stderr, "legacy worker has no recorded profile name") ||
		!strings.Contains(stderr, "engineer") {
		t.Fatalf("bounded legacy send = (%d, %q, %q), sends=%d", code, out, stderr, sends)
	}
}

func TestRouteTokenBindsEffortPolicyAndGuidance(t *testing.T) {
	f := fixture(t, 3)
	home := t.TempDir()
	for _, name := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
		t.Setenv(name, "")
	}
	configure := func(guidance, minimum, maximum string) {
		writeProfileConfig(t, fmt.Sprintf(`[accounts]
team = %q
[profiles.engineer]
account = 'team'
sandbox = 'read-only'
effort = 'high'
minimum_effort = %q
maximum_effort = %q
guidance = %q
[categories]
implementation = 'engineer'
[routing.implementation]
max_attempts = 2
`, home, minimum, maximum, guidance))
	}
	args := []string{"profiles", "route", "-category", "implementation"}
	configure("First advice", "medium", "max")
	initial := readRoutePreview(t, f.terminal, args...)
	if initial.Route.Token == "" || initial.Route.Selected != "engineer" || initial.Route.Remaining != 2 ||
		initial.Account != "team" || initial.Sandbox != "read-only" {
		t.Fatalf("initial route did not use configured routing and account: %+v", initial)
	}
	for _, tc := range []struct{ guidance, minimum, maximum string }{
		{"Revised advice", "medium", "max"},
		{"First advice", "high", "max"},
		{"First advice", "medium", "xhigh"},
	} {
		configure(tc.guidance, tc.minimum, tc.maximum)
		next := readRoutePreview(t, f.terminal, args...)
		if next.Route.Token == initial.Route.Token || sameRoutePlan(initial.Route.Plan, next.Route.Plan) ||
			next.Route.Selected != initial.Route.Selected || next.Route.Remaining != initial.Route.Remaining ||
			next.Account != initial.Account || next.Sandbox != initial.Sandbox || next.Effort != initial.Effort {
			t.Fatalf("policy change did not invalidate just the previous decision: %+v", next)
		}
		code, stdout, stderr := invoke(f.terminal, "worker", "start", "run", "task",
			"-brief", f.brief, "-category", "implementation", "-route-token", initial.Route.Token)
		if code != 1 || stdout != "" || !strings.Contains(stderr, "route decision changed") {
			t.Fatalf("stale live start = (%d, %s, %q)", code, stdout, stderr)
		}
	}
	for _, mutate := range []func(*profile.Candidate){
		func(c *profile.Candidate) {
			c.Settings.GuidanceApplicabilityUncertain = true
		},
		func(c *profile.Candidate) {
			c.Sources = maps.Clone(c.Sources)
			c.Sources["guidance"] = "changed"
		},
		func(c *profile.Candidate) {
			c.EffortPolicy.OrderedLevels = slices.Clone(c.EffortPolicy.OrderedLevels)
			c.EffortPolicy.OrderedLevels[0] = "changed"
		},
	} {
		original := initial.Route.Plan
		next := original
		next.Candidates = slices.Clone(original.Candidates)
		mutate(&next.Candidates[0])
		if sameRoutePlan(original, next) {
			t.Fatal("candidate metadata was missing from route plan comparison")
		}
	}
}

func TestExampleTomlValidAsProjectConfig(t *testing.T) {
	example, err := os.ReadFile("../../example.toml")
	if err != nil {
		t.Fatal(err)
	}
	f := fixture(t, 3)
	writeProfileTestFile(t, ".koryphos.toml", string(example), 0600)
	summaries, err := profile.InspectAll(f.repo)
	if err != nil {
		t.Fatalf("example.toml failed as project config: %v", err)
	}
	var names []string
	for _, s := range summaries {
		names = append(names, s.Profile)
	}
	for _, want := range []string{"default", "engineer", "reviewer", "researcher", "oc-engineer", "oc-reviewer", "neon"} {
		if !slices.Contains(names, want) {
			t.Fatalf("example.toml missing profile %q in %v", want, names)
		}
	}
}
