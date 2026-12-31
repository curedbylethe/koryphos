package profile

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestEffortPolicyHarnesses(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		harness, model, sandbox string
		levels                  []string
		unsupported             string
	}{
		{"codex", "", "", []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}, ""},
		{"claude", "", "", []string{"low", "medium", "high", "xhigh", "max"}, ""},
		{"opencode", "provider/example#variant", "read-only", nil, "model variants have no CLI-enforced effort hierarchy"},
		{"opencode-native", "provider/example#variant", "read-only", nil, "model variants have no CLI-enforced effort hierarchy"},
		{"antigravity", "example-id", "", nil, "Select a model ID with the desired effort"},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			root, user, _ := testConfig(t)
			executable := tc.harness
			if executable == "antigravity" {
				executable = "agy"
			}
			writeFile(t, filepath.Join(bin, executable), "#!/bin/sh\nexit 0\n", 0700)
			plain := Settings{Harness: tc.harness, Model: tc.model, Sandbox: tc.sandbox}
			withPolicy := plain
			withPolicy.Guidance = "  advisory text\n非 ASCII\t "
			config := "[profiles.default]\nharness = '" + tc.harness + "'\nguidance = '''" + withPolicy.Guidance + "'''\n"
			if tc.model != "" {
				config += "model = '" + tc.model + "'\n"
			}
			if tc.sandbox != "" {
				config += "sandbox = '" + tc.sandbox + "'\n"
			}
			if tc.levels != nil {
				plain.Effort, withPolicy.Effort = "high", "high"
				withPolicy.MinimumEffort, withPolicy.MaximumEffort = "medium", "xhigh"
				config += "effort = 'high'\nminimum_effort = 'medium'\nmaximum_effort = 'xhigh'\n"
			}
			writeFile(t, user, config, 0600)
			s, err := Resolve(root, "", Settings{}, Settings{})
			if err != nil || s.Guidance != withPolicy.Guidance {
				t.Fatalf("resolved guidance = %q, %v", s.Guidance, err)
			}
			policy := s.EffortPolicy()
			want := EffortPolicy{tc.levels != nil, tc.levels, withPolicy.MinimumEffort, withPolicy.MaximumEffort}
			if !reflect.DeepEqual(policy, want) {
				t.Fatalf("effort policy = %+v, want %+v", policy, want)
			}
			if policy.Enforced {
				policy.OrderedLevels[0] = "changed"
				if !slices.Equal(s.EffortPolicy().OrderedLevels, tc.levels) {
					t.Fatal("returned levels mutated the harness ordering")
				}
			}
			baseline, err := WorkerCommand(plain, root)
			argv, guidedErr := WorkerCommand(withPolicy, root)
			if err != nil || guidedErr != nil || !slices.Equal(argv, baseline) {
				t.Fatalf("launch args changed with policy: %q, %v vs %q, %v", argv, guidedErr, baseline, err)
			}
			if tc.unsupported != "" {
				for _, bound := range []string{"minimum_effort", "maximum_effort"} {
					writeFile(t, user, config+bound+" = 'high'\n", 0600)
					if _, err := InspectAll(root); err == nil || !strings.Contains(err.Error(), bound) ||
						!strings.Contains(err.Error(), tc.unsupported) || !strings.Contains(err.Error(), "guidance") {
						t.Fatalf("%s error = %v", bound, err)
					}
				}
			}
		})
	}
}

func TestProfilePolicyConfigValidation(t *testing.T) {
	const private = "private guidance marker"
	for _, tc := range []struct{ name, input, want string }{
		{"invalid minimum", "minimum_effort = 'extreme'", "unsupported Codex minimum_effort"},
		{"invalid Claude maximum", "harness = 'claude'\nmaximum_effort = 'ultra'", "unsupported Claude maximum_effort"},
		{"inverted", "minimum_effort = 'high'\nmaximum_effort = 'medium'", "exceeds maximum_effort"},
		{"below", "effort = 'low'\nminimum_effort = 'medium'", "below minimum_effort"},
		{"above", "effort = 'xhigh'\nmaximum_effort = 'high'", "above maximum_effort"},
		{"Claude effort", "harness = 'claude'\neffort = 'none'\nmaximum_effort = 'high'", "unsupported Claude effort"},
		{"empty bound", "minimum_effort = ''", "minimum_effort"},
		{"empty guidance", "guidance = ''", "guidance"},
		{"whitespace", `guidance = " \t \n \u00a0 "`, "guidance must be nonempty"},
		{"non-string", "guidance = ['" + private + "']", "guidance must be a nonempty string"},
		{"malformed", `guidance = 2026-99-99`, "invalid TOML at line"},
		{"oversized UTF-8", "guidance = '" + strings.Repeat("é", 2049) + private + "'", "4096 bytes"},
		{"NUL", `guidance = "` + private + `\u0000"`, "disallowed control character"},
		{"BEL", `guidance = "` + private + `\u0007"`, "disallowed control character"},
		{"ESC", `guidance = "` + private + `\u001b"`, "disallowed control character"},
		{"DEL", `guidance = "` + private + `\u007f"`, "disallowed control character"},
		{"C1", `guidance = "` + private + `\u0085"`, "disallowed control character"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, user, _ := testConfig(t)
			writeFile(t, user, "[profiles.other]\n"+tc.input+"\n", 0600)
			if summaries, err := InspectAll(root); err == nil || summaries != nil ||
				!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), private) {
				t.Fatalf("inspection = %+v, %v; want %q without guidance", summaries, err, tc.want)
			}
		})
	}
	for _, key := range []string{"minimum_effort", "maximum_effort", "guidance"} {
		t.Run("project "+key, func(t *testing.T) {
			root, _, project := testConfig(t)
			for _, value := range []string{"'" + private + "'", "123", "['" + private + "']"} {
				writeFile(t, project, "[profiles.default]\n"+key+" = "+value+"\n", 0600)
				if _, err := InspectAll(root); err == nil ||
					!strings.Contains(err.Error(), key+" belongs in user config. Omit it from project config") ||
					strings.Contains(err.Error(), private) {
					t.Fatalf("project %s error = %v", key, err)
				}
			}
		})
	}
}

func TestInspectAllKeepsResolvedSettingsOnLaunchErrors(t *testing.T) {
	root, user, project := testConfig(t)
	const home = "/private-configured-account"
	guidance := strings.Repeat("é", 2048)
	writeFile(t, user, `[accounts]
team = '`+home+`'
[profiles.default]
account = 'team'
minimum_effort = 'high'
guidance = '`+guidance+`'
[profiles.ag]
harness = 'antigravity'
[profiles.restricted]
harness = 'claude'
sandbox = 'plan'
`, 0600)
	writeFile(t, project, "[profiles.restricted]\nsandbox = 'default'\n[profiles.valid]\nmodel = 'example'\n", 0600)
	t.Setenv("PATH", "")
	result, err := InspectAll(root)
	if err != nil || len(result) != 4 {
		t.Fatalf("InspectAll = %+v, %v", result, err)
	}
	for i, want := range []struct{ profile, diagnostic string }{
		{"ag", "requires an explicit model ID"},
		{"default", "inherited harness effort cannot satisfy configured effort bounds"},
		{"restricted", "weakens the user sandbox setting"},
		{"valid", ""},
	} {
		got := result[i]
		if got.Profile != want.profile || (want.diagnostic == "" && got.ValidationError != "") ||
			!strings.Contains(got.ValidationError, want.diagnostic) {
			t.Fatalf("summary %d = %+v, want %+v", i, got, want)
		}
	}
	got := result[1]
	if got.Settings.Account != "team" || got.Settings.Guidance != guidance || got.Settings.Harness != "codex" ||
		!got.GuidanceAdvisory || got.EffortPolicy.MinimumEffort != "high" || got.Sources["guidance"] != "user_profile" ||
		got.Sources["minimum_effort"] != "user_profile" || got.Sources["harness"] != "harness_default" ||
		got.Sources["maximum_effort"] != "" || !slices.Contains(got.Inherited, "effort") ||
		result[2].Settings.Sandbox != "default" || result[2].Sources["sandbox"] != "project_profile" {
		t.Fatalf("resolved layers or sources did not survive launch validation")
	}
	out, err := json.Marshal(result)
	if err != nil || strings.Contains(string(out), home) {
		t.Fatalf("profile summaries leaked the account home or failed to marshal: %v", err)
	}
	out, err = json.Marshal(result[3].Settings)
	if err != nil || strings.Contains(string(out), "minimum_effort") || strings.Contains(string(out), "maximum_effort") ||
		strings.Contains(string(out), "guidance") {
		t.Fatalf("legacy settings = %s, %v", out, err)
	}
}

func TestGuidanceApplicability(t *testing.T) {
	const advice = "Use medium for bounded work."
	model := Settings{Model: "model-a", Guidance: advice}
	harness := Settings{Harness: "codex", Guidance: advice}
	generic := Settings{Guidance: advice}
	otherModel := Settings{Model: "model-b"}
	otherHarness := Settings{Harness: "claude"}
	for _, tc := range []struct {
		name                              string
		user, project, invocation, worker Settings
		uncertain                         bool
	}{
		{"project model change", model, otherModel, Settings{}, Settings{}, true},
		{"invocation model change", model, Settings{}, otherModel, Settings{}, true},
		{"worker model change", model, Settings{}, Settings{Model: "model-a"}, otherModel, true},
		{"worker restores configured model", model, otherModel, otherModel, Settings{Model: "model-a"}, false},
		{"same model and default harness", model, Settings{}, Settings{Model: "model-a", Harness: "codex", Effort: "medium"}, Settings{}, false},
		{"project harness change against default", model, otherHarness, Settings{}, Settings{}, true},
		{"invocation harness change", harness, Settings{}, otherHarness, Settings{}, true},
		{"worker harness change", harness, Settings{}, Settings{Harness: "codex"}, otherHarness, true},
		{"harness-only guidance survives model change", harness, otherModel, Settings{}, Settings{}, false},
		{"fully generic guidance survives both changes", generic, otherHarness, otherModel, Settings{}, false},
		{"without guidance", Settings{Model: "model-a"}, otherModel, otherHarness, Settings{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := config{Profiles: map[string]Settings{defaultName: tc.user}}
			project := config{Profiles: map[string]Settings{defaultName: tc.project}}
			s, err := resolveSettings(defaultName, user, project, tc.invocation, tc.worker, nil)
			if err != nil || s.Guidance != tc.user.Guidance || s.GuidanceApplicabilityUncertain != tc.uncertain {
				t.Fatalf("resolved settings = %+v, %v; want uncertainty %t", s, err, tc.uncertain)
			}
		})
	}
}
