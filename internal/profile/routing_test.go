package profile

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOrderedCategoriesAndPolicyValidation(t *testing.T) {
	root, user, project := testConfig(t)
	const profiles = "[profiles.reader]\nsandbox = 'read-only'\n[profiles.second]\n"
	var list strings.Builder
	list.WriteString("[categories]\n")
	for _, category := range categories {
		fmt.Fprintf(&list, "%s = ['reader', 'second', 'default']\n", category)
	}
	writeFile(t, user, profiles+list.String()+`
[routing]
max_attempts = 3
[routing.implementation]
on_defect = 'escalate'
escalate_to = 'remediation'
[routing.implementation.remediation]
profiles = ['second']
max_attempts = 2
`, 0600)
	for _, category := range categories {
		plan, err := buildRoute(root, RouteRequest{Category: category})
		if err != nil || !slices.Equal(plan.Policy.Profiles, []string{"reader", "second", "default"}) ||
			plan.Policy.MaxAttempts != 3 || !plan.Routed {
			t.Fatalf("%s route = %+v, %v", category, plan, err)
		}
	}
	phase, err := buildRoute(root, RouteRequest{Category: "implementation", Phase: "remediation"})
	if err != nil || !slices.Equal(phase.Policy.Profiles, []string{"second"}) || phase.Policy.MaxAttempts != 2 {
		t.Fatalf("phase = %+v, %v", phase, err)
	}
	name := "default"
	plan, err := buildRoute(root, RouteRequest{Category: "implementation", Profile: &name})
	if err != nil || !plan.Explicit || !slices.Equal(plan.Policy.Profiles, []string{"default"}) {
		t.Fatalf("explicit default = %+v, %v", plan, err)
	}

	writeFile(t, project, "[routing]\n", 0600)
	if _, err := buildRoute(root, RouteRequest{}); err == nil || !strings.Contains(err.Error(), "routing is user-only") {
		t.Fatalf("project policy = %v", err)
	}
	for _, setting := range []string{
		"harness = 'claude'", "model = 'project'", "effort = 'high'", "speed = 'fast'",
		"sandbox = 'workspace-write'", "mode = 'exec'", "skill = 'project'", "workflow = 'project'",
	} {
		writeFile(t, project, "[profiles.reader]\n"+setting+"\n", 0600)
		if _, err := buildRoute(root, RouteRequest{Category: "implementation"}); err == nil ||
			!strings.Contains(err.Error(), "trusted routed setting") {
			t.Fatalf("project override %s = %v", setting, err)
		}
	}
	writeFile(t, user, profiles+"[categories]\nimplementation = 'reader'\n", 0600)
	legacy, err := buildRoute(root, RouteRequest{Category: "implementation"})
	if err != nil || legacy.Routed || legacy.Candidates[0].Settings.Workflow != "project" {
		t.Fatalf("legacy string = %+v, %v", legacy, err)
	}
	writeFile(t, project, "", 0600)
	for _, tc := range []struct{ config, want string }{
		{"[categories]\nreview = []", "nonempty array"},
		{"[categories]\nreview = ['reader', 'reader']", "duplicate profile"},
		{"[categories]\nreview = ['missing']", "unknown user profile"},
		{"[routing]\nprofiles = []", "nonempty array"},
		{"[routing]\nprofiles = ['missing']", "unknown user profile"},
		{"[routing]\nmax_attempts = 0", "positive integer"},
		{"[routing]\non_rate_limit = 'retry'", "requires one of"},
		{"[routing.implementation]\non_review_escalation = 'escalate'\nescalate_to = 'remediation'\nmax_attempts = 2", "invalid escalation destination"},
		{"[routing]\non_auth = 'fallback'", "unknown routing setting"},
		{"[routing.typo]\n", "unknown routing setting"},
		{"[routing.review]\nescalate_to = 'review'", "escalation cycle"},
		{"[routing.review]\nescalate_to = 'implementation'\n[routing.implementation]\nescalate_to = 'review'", "escalation cycle"},
		{"[routing.implementation]\nescalate_to = 'remediation'\n[routing.implementation.remediation]\nescalate_to = 'implementation'", "escalation cycle"},
	} {
		writeFile(t, user, profiles+tc.config+"\n", 0600)
		if _, err := List(root); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %s", tc.config, err, tc.want)
		}
	}
}

func TestRoutedLaunchUsesResolvedAccountAndPostOverlayGate(t *testing.T) {
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
		t.Setenv(key, "")
	}
	root, user, project := testConfig(t)
	bin, home, other := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	writeFile(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexit 99\n", 0700)
	config := func(home string) string {
		return fmt.Sprintf(`
[accounts]
team = %q
other = %q
[profiles.reader]
account = 'team'
sandbox = 'read-only'
[profiles.second]
account = 'team'
sandbox = 'read-only'
[categories]
implementation = ['reader', 'second']
`, home, other)
	}
	writeFile(t, user, config(home), 0600)
	writeFile(t, project, "concurrency = 2\n[profiles.reader]\nplacement = 'right'\n", 0600)
	req := RouteRequest{Category: "implementation", Invocation: Settings{Model: "invocation", Effort: "high"},
		Worker: Settings{Model: "worker"}}
	plan, err := ResolveRoute(context.Background(), root, root, req)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range plan.Candidates {
		if c.Status != "eligible" || c.Settings.Model != "worker" || c.Sources["model"] != "worker" ||
			c.Settings.Effort != "high" || c.Sources["effort"] != "invocation" || c.Settings.Concurrency != 2 ||
			c.Sources["concurrency"] != "project" || c.Sources["account"] != "user_profile" {
			t.Fatalf("merged candidate = %+v", c)
		}
	}
	first, second := plan.Candidates[0], plan.Candidates[1]
	if first.Settings.Placement != "right" || first.Sources["placement"] != "project_profile" ||
		second.TransitionBlock(first.Settings, first.Binding()) != "" {
		t.Fatalf("placement or verified transition mismatch: %+v", first)
	}
	writeFile(t, user, config(other), 0600)
	argv, err := first.WorkerCommand(root)
	public, _ := json.Marshal(plan)
	if err != nil || !strings.Contains(argv[1], filepath.Base(home)) ||
		strings.Contains(string(public), home) || strings.Contains(string(public), "CODEX_HOME") {
		t.Fatalf("resolved command or redaction failed: %v, %s", err, public)
	}
	changed, err := ResolveRoute(context.Background(), root, root, req)
	if err != nil || changed.Candidates[0].TransitionBlock(first.Settings, first.Binding()) != "account_continuity_unverified" {
		t.Fatalf("alias rebind = %+v, %v", changed, err)
	}
	req.Worker.Sandbox = "workspace-write"
	req.Worker.Account = "other"
	stopped, err := ResolveRoute(context.Background(), root, root, req)
	if err != nil || stopped.Candidates[0].Reason != "permission_or_account_regression" {
		t.Fatalf("routed post-overlay gate = %+v, %v", stopped, err)
	}
	req.Worker.Sandbox = "read-only"
	stopped, err = ResolveRoute(context.Background(), root, root, req)
	if err != nil || stopped.Candidates[0].Reason != "permission_or_account_regression" {
		t.Fatalf("routed account gate = %+v, %v", stopped, err)
	}
}

func TestPhaseBlockAccountContinuity(t *testing.T) {
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
		t.Setenv(key, "")
	}
	candidate := Candidate{Settings: Settings{Harness: "codex"}, accountHome: t.TempDir()}
	candidate.resolvePreviewHome("")
	binding := candidate.SessionBinding()
	if binding == "" || candidate.PhaseBlock(candidate.Settings, "", binding) != "" {
		t.Fatal("matching inherited binding did not authorize escalation")
	}
	if got := candidate.PhaseBlock(candidate.Settings, "", ""); got != "account_continuity_unverified" {
		t.Fatalf("missing saved inherited binding: %q", got)
	}
	previous := candidate.Settings
	previous.Account = "old-account"
	if got := candidate.PhaseBlock(previous, "", binding); got != "account_continuity_unverified" {
		t.Fatalf("changed account: %q", got)
	}
}

func TestInheritedBindingFreezesAccountAtSelection(t *testing.T) {
	for _, file := range []string{"auth.json", "config.toml"} {
		t.Run(file, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
				t.Setenv(key, "")
			}
			candidate := Candidate{Settings: Settings{Harness: "codex"}}
			candidate.resolvePreviewHome("")
			binding := candidate.InheritedBinding()
			if binding == "" || binding != candidate.SessionBinding() || candidate.VerifyInheritedBinding(binding) != nil ||
				candidate.VerifyInheritedBinding("") == nil || candidate.Binding() != "" {
				t.Fatal("inherited binding was not captured separately from the explicit binding")
			}
			if err := os.WriteFile(filepath.Join(home, file), []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
			if candidate.InheritedBinding() != binding || candidate.VerifyInheritedBinding(binding) == nil ||
				candidate.PhaseBlock(candidate.Settings, "", binding) != "" {
				t.Fatal("binding drift did not preserve the selection snapshot and fail revalidation")
			}
		})
	}
}

func TestNestedRouteEscalationCycleFailsParsing(t *testing.T) {
	root, user, _ := testConfig(t)
	writeFile(t, user, `
[routing.implementation.remediation]
on_defect = 'escalate'
escalate_to = 'mechanical'
[routing.mechanical.remediation]
on_defect = 'escalate'
escalate_to = 'implementation'
`, 0600)
	if _, err := List(root); err == nil || !strings.Contains(err.Error(), "escalation cycle") {
		t.Fatalf("nested escalation cycle = %v", err)
	}
}

func TestRouteExplicitSamePhaseEscalationFailsParsing(t *testing.T) {
	root, user, _ := testConfig(t)
	writeFile(t, user, `
[routing.implementation]
max_attempts = 3
on_defect = 'escalate'
[routing.implementation.remediation]
on_defect = 'escalate'
`, 0600)
	if _, err := List(root); err == nil || !strings.Contains(err.Error(), `escalation cycle at "implementation/remediation"`) {
		t.Fatalf("same-phase escalation = %v", err)
	}
}
