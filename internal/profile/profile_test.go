package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testConfig(t *testing.T) (root, user, project string) {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	root = t.TempDir()
	return root, filepath.Join(xdg, "koryphos", "config.toml"), filepath.Join(root, ".koryphos.toml")
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestResolveDefaultsAndList(t *testing.T) {
	root, user, project := testConfig(t)
	got, err := Resolve(root, "", Settings{}, Settings{})
	want := Settings{Harness: "codex", Mode: "interactive", Sandbox: "workspace-write", Placement: "tab", Concurrency: 4}
	if err != nil || got != want {
		t.Fatalf("Resolve = %+v, %v; want %+v", got, err, want)
	}
	writeFile(t, user, Example+"\n[profiles.zeta]\n[profiles.same]\n", 0600)
	writeFile(t, project, "[profiles.alpha]\n[profiles.same]\n", 0600)
	names, err := List(root)
	if want := []string{"alpha", "default", "same", "zeta"}; err != nil || !reflect.DeepEqual(names, want) {
		t.Fatalf("List = %v, %v; want %v", names, err, want)
	}
	if _, err := Resolve(root, "missing", Settings{}, Settings{}); err == nil {
		t.Fatal("expected an error for an unknown profile")
	}
}

func TestResolvePrecedence(t *testing.T) {
	root, user, project := testConfig(t)
	writeFile(t, user, `concurrency = 2
placement = "right"
[accounts]
team = "/absolute/account home"
[profiles.delivery]
model = "user-model"
account = "team"
native_profile = "review"
effort = "low"
skill = "user-skill"
concurrency = 3
`, 0600)
	writeFile(t, project, `concurrency = 5
placement = "down"
[profiles.delivery]
model = "project-model"
effort = "medium"
mode = "exec"
concurrency = 6
`, 0600)
	invocation := Settings{Effort: "high", Model: "invocation-model", Skill: "invocation-skill"}
	worker := Settings{Model: "worker-model", Workflow: "worker-workflow"}
	got, err := Resolve(root, "delivery", invocation, worker)
	want := Settings{Harness: "codex", Model: "worker-model", Effort: "high", Account: "team", Sandbox: "workspace-write",
		Skill: "invocation-skill", Workflow: "worker-workflow", Mode: "exec", Placement: "down", NativeProfile: "review", Concurrency: 6}
	if err != nil || got != want {
		t.Fatalf("Resolve = %+v, %v; want %+v", got, err, want)
	}
	got, err = Resolve(root, "delivery", Settings{Placement: "tab", Concurrency: 7}, Settings{Concurrency: 8})
	if err != nil || got.Model != "project-model" || got.Skill != "user-skill" || got.Concurrency != 8 || got.Placement != "tab" {
		t.Fatalf("Resolve = %+v, %v", got, err)
	}
}

func TestUserConfigHomeFallback(t *testing.T) {
	root, _, _ := testConfig(t)
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeFile(t, filepath.Join(homeDir, ".config", "koryphos", "config.toml"), "concurrency = 9", 0600)
	got, err := Resolve(root, "", Settings{}, Settings{})
	if err != nil || got.Concurrency != 9 {
		t.Fatalf("Resolve = %+v, %v", got, err)
	}
}

func TestConfigRejectsSymlinkToFIFO(t *testing.T) {
	root, _, project := testConfig(t)
	fifo := filepath.Join(t.TempDir(), "config-pipe")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fifo, project); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := List(root)
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("List error = %v; want a regular-file error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("List blocked on a FIFO with no writer")
	}
}

func TestConfigSizeLimit(t *testing.T) {
	root, _, project := testConfig(t)
	const maxSize = 1 << 20
	content := "#" + strings.Repeat("x", maxSize-1)
	writeFile(t, project, content, 0600)
	if _, err := List(root); err != nil {
		t.Fatalf("List rejected config at the size limit: %v", err)
	}
	writeFile(t, project, content+"x", 0600)
	if _, err := List(root); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("List error = %v; want a size-limit error", err)
	}
}

func TestStrictConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name, input string
		project     bool
		want        string
	}{
		{name: "unknown", input: "extra = 'private value'", want: "unknown setting extra. Accepted keys are concurrency, placement, profiles, accounts, categories"},
		{name: "project unknown", input: "extra = 'private value'", project: true, want: "unknown setting extra. Accepted keys are concurrency, placement, profiles"},
		{name: "case sensitive", input: "Concurrency = 4", want: "unknown setting Concurrency. Accepted keys are concurrency, placement, profiles, accounts, categories"},
		{name: "profile unknown", input: "[profiles.default]\nspeeed = 'private value'", want: "unknown setting profiles.default.speeed. Accepted keys are harness, model, effort, speed, sandbox, skill, workflow, mode, placement, concurrency, account, native_profile, minimum_effort, maximum_effort, guidance"},
		{name: "profile case sensitive", input: "[profiles.default]\nHarness = 'codex'", want: "unknown setting Harness. Accepted keys are harness, model, effort, speed, sandbox, skill, workflow, mode, placement, concurrency, account, native_profile, minimum_effort, maximum_effort, guidance"},
		{name: "profile name", input: "[profiles.'bad.name']", want: `invalid profile name "bad.name". Use ASCII letters, digits, underscores and hyphens, with no leading hyphen`},
		{name: "wrong type", input: "concurrency = '4'"},
		{name: "wrong profile shape", input: "[[profiles.default]]"},
		{name: "wrong settings shape", input: "[profiles.default.model]"},
		{name: "duplicate", input: "concurrency = 2\nconcurrency = 3"},
		{name: "zero", input: "concurrency = 0"},
		{name: "empty", input: "[profiles.default]\nmode = ''"},
		{name: "relative account", input: "[accounts]\nwork = '~/codex'"},
		{name: "bad alias", input: "[accounts]\n'-work' = '/codex'"},
		{name: "missing account", input: "[profiles.default]\naccount = 'work'"},
		{name: "project accounts table", input: "[accounts]", project: true},
		{name: "project account selection", input: "[profiles.other]\naccount = 'work'", project: true},
		{name: "project native profile", input: "[profiles.other]\nnative_profile = 'work'", project: true},
		{name: "sandbox downgrade", input: "[profiles.other]\nsandbox = 'danger-full-access'", project: true},
		{name: "Claude automatic edits", input: "[profiles.other]\nsandbox = 'acceptEdits'", project: true},
		{name: "option injection", input: "[profiles.other]\nmodel = '--config'", project: true},
		{name: "executable", input: "[profiles.other]\nexecutable = '/bin/sh'", project: true},
		{name: "arbitrary flags", input: "[profiles.other]\nflags = ['-c']", project: true},
		{name: "secrets", input: "[profiles.other.env]\nTOKEN = 'private value'", project: true, want: "unknown setting profiles.other.env. Accepted keys are harness, model, effort, speed, sandbox, skill, workflow, mode, placement, concurrency"},
		{name: "bad skill", input: "[profiles.other]\nskill = '$review'", project: true},
		{name: "bad workflow", input: "[profiles.other]\nworkflow = '/review'", project: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, user, project := testConfig(t)
			path := user
			if tt.project {
				path = project
			}
			writeFile(t, path, tt.input, 0600)
			_, err := List(root)
			if err == nil {
				t.Fatal("List accepted invalid config")
			}
			if tt.want != "" && (!strings.HasSuffix(err.Error(), tt.want) || strings.Contains(err.Error(), "private value")) {
				t.Fatalf("List error = %v; want %q without the unknown value", err, tt.want)
			}
			if _, err := Resolve(root, "", Settings{}, Settings{Model: "test"}); err == nil {
				t.Fatal("Resolve accepted invalid config")
			}
		})
	}
}

func TestProjectSandboxCannotWeakenUserProfile(t *testing.T) {
	root, user, project := testConfig(t)
	writeFile(t, user, "[profiles.default]\nsandbox = 'read-only'", 0600)
	writeFile(t, project, "[profiles.default]\nsandbox = 'workspace-write'", 0600)
	if _, err := Resolve(root, "", Settings{}, Settings{}); err == nil {
		t.Fatal("expected a downgrade error")
	}
}

func TestCategoryConfigValidation(t *testing.T) {
	for _, tt := range []struct {
		name, contents, want string
	}{
		{"unknown", "categories = { triage = 'default' }", `unsupported category "triage"`},
		{"empty category", "[categories]\n'' = 'default'\n", "category name must be nonempty"},
		{"empty target", "[categories]\nreview = ''\n", `category "review" requires a profile name`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, user, _ := testConfig(t)
			writeFile(t, user, tt.contents, 0600)
			if _, err := List(root); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("List error = %v; want %q", err, tt.want)
			}
		})
	}
}

func TestFileDiagnosticsUseNamedHarness(t *testing.T) {
	for _, tt := range []struct {
		name, harness, setting, want string
		project                      bool
	}{
		{"Claude effort", "claude", "effort = 'extreme'", `unsupported Claude effort "extreme". Accepted values are low, medium, high, xhigh, max`, false},
		{"Claude speed", "claude", "speed = 'turbo'", `speed "turbo" is Codex-only. Omit speed for claude`, true},
		{"OpenCode speed", "opencode", "speed = ''", `speed "" is Codex-only. Omit speed for opencode`, false},
		{"Claude account", "claude", "account = 'unknown'", `account "unknown" is Codex-only. Omit account for claude`, false},
		{"OpenCode account", "opencode", "account = 'unknown'", `account "unknown" is Codex-only. Omit account for opencode`, false},
		{"Claude project sandbox", "claude", "sandbox = 'extreme'", `unsupported project sandbox "extreme". Accepted values are default, plan`, true},
		{"OpenCode effort", "opencode", "effort = 'extreme'", `unsupported effort "extreme". Accepted values are none, minimal, low, medium, high, xhigh, max, ultra`, false},
		{"unspecified harness", "", "effort = 'extreme'", `unsupported effort "extreme". Accepted values are none, minimal, low, medium, high, xhigh, max, ultra`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, user, project := testConfig(t)
			path := user
			if tt.project {
				path = project
			}
			input := "[profiles.review]\n" + tt.setting + "\n"
			if tt.harness != "" {
				input += "harness = '" + tt.harness + "'\n"
			}
			writeFile(t, path, input, 0600)
			if _, err := Resolve(root, "review", Settings{Harness: "codex"}, Settings{}); err == nil || !strings.HasSuffix(err.Error(), tt.want) {
				t.Fatalf("Resolve error = %v; want %q", err, tt.want)
			}
		})
	}
}

func TestFileHarnessCanBeOverridden(t *testing.T) {
	root, user, _ := testConfig(t)
	writeFile(t, user, "[accounts]\nwork = '/codex'\n[profiles.review]\nharness = 'claude'\neffort = 'ultra'\nspeed = 'fast'\naccount = 'work'\n", 0600)
	got, err := Resolve(root, "review", Settings{Harness: "codex"}, Settings{})
	if err != nil || got.Harness != "codex" || got.Effort != "ultra" || got.Speed != "fast" || got.Account != "work" {
		t.Fatalf("Resolve with harness override = %+v, %v", got, err)
	}
}

func TestCommandCodex(t *testing.T) {
	root, user, _ := testConfig(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	codex := filepath.Join(bin, "codex")
	writeFile(t, codex, "#!/bin/sh\nexit 99\n", 0700)
	got, err := Command(Settings{}, root, "")
	if want := []string{codex, "-C", root, "--approve-for-me"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Command = %v, %v; want %v", got, err, want)
	}

	writeFile(t, user, "[accounts]\nwork = '/absolute/account home'\n", 0600)
	s := Settings{Mode: "exec", Account: "work", Model: "model", Effort: "high", Speed: "fast", NativeProfile: "native", Skill: "review", Workflow: "plan"}
	// The manager can persist resolved settings as JSON before dispatch.
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"native_profile":"native"`) {
		t.Fatalf("incorrect JSON field name: %s", data)
	}
	var reloaded Settings
	if err := json.Unmarshal(data, &reloaded); err != nil || reloaded != s {
		t.Fatalf("settings round trip = %+v, %v", reloaded, err)
	}
	report := filepath.Join(root, "report with spaces.md")
	got, err = Command(reloaded, root, report)
	want := []string{"/usr/bin/env", "CODEX_HOME=/absolute/account home", codex, "exec", "-o", report, "--no-subagents",
		"-C", root, "--approve-for-me", "-m", "model", "-p", "native", "-c", "model_reasoning_effort=high", "-c", "service_tier=fast", "--"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Command = %v, %v; want %v", got, err, want)
	}
	got, err = Command(Settings{Sandbox: "read-only"}, root, "")
	if want := []string{codex, "-C", root, "--sandbox", "read-only"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Command = %v, %v; want %v", got, err, want)
	}
}

func TestProfilePathsPreserveSymlinkParents(t *testing.T) {
	testConfig(t)
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	child := filepath.Join(repo, "child")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	codex := filepath.Join(bin, "codex")
	writeFile(t, codex, "#!/bin/sh\nexit 99\n", 0700)
	writeFile(t, filepath.Join(repo, ".koryphos.toml"), "[profiles.project]", 0600)
	writeFile(t, filepath.Join(repo, "koryphos", "config.toml"), "[profiles.user]", 0600)
	dir := base + "/link/.."
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Chdir(base)

	report := dir + "/report.md"
	want := []string{codex, "exec", "-o", report, "--no-subagents", "-C", dir, "--approve-for-me", "--"}
	for _, root := range []string{dir, "link/.."} {
		got, err := Command(Settings{Mode: "exec"}, root, root+"/report.md")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Command for %q = %v, %v; want %v", root, got, err, want)
		}
		names, err := List(root)
		if want := []string{"default", "project", "user"}; err != nil || !reflect.DeepEqual(names, want) {
			t.Errorf("List for %q = %v, %v; want %v", root, names, err, want)
		}
	}
}

func TestCommandClaude(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	claude := filepath.Join(bin, "claude")
	writeFile(t, claude, "#!/bin/sh\nexit 99\n", 0700)
	got, err := Command(Settings{Harness: "claude", Model: "sonnet", Effort: "high", Sandbox: "plan"}, dir, "")
	want := []string{claude, "--model", "sonnet", "--effort", "high", "--permission-mode", "plan"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Command = %v, %v; want %v", got, err, want)
	}
}

func TestCommandOpenCode(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	binary := filepath.Join(bin, "opencode")
	writeFile(t, binary, "#!/bin/sh\nexit 99\n", 0700)
	got, err := Command(Settings{Harness: "opencode"}, dir, "")
	if want := []string{binary, dir}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Command = %v, %v; want %v", got, err, want)
	}
}

func opencodeConfigArg(t *testing.T, argv []string) map[string]any {
	t.Helper()
	if len(argv) != 6 || argv[0] != "/usr/bin/env" || !strings.HasPrefix(argv[1], "OPENCODE_CONFIG_CONTENT=") ||
		!strings.HasPrefix(argv[2], "XDG_STATE_HOME=") || !filepath.IsAbs(strings.TrimPrefix(argv[2], "XDG_STATE_HOME=")) ||
		argv[4] != "--standalone" {
		t.Fatalf("managed argv = %q; want env config content, state home, binary, --standalone, dir", argv)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(argv[1], "OPENCODE_CONFIG_CONTENT=")), &config); err != nil {
		t.Fatalf("config content is not JSON: %v", err)
	}
	return config
}

func TestCommandOpenCodeManaged(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	for _, harness := range []string{"opencode", "opencode-native"} {
		binary := filepath.Join(bin, harness)
		writeFile(t, binary, "#!/bin/sh\nexit 99\n", 0700)

		got, err := Command(Settings{Harness: harness}, dir, "")
		if want := []string{binary, dir}; err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s legacy Command = %v, %v; want %v", harness, got, err, want)
		}
		worker, err := WorkerCommand(Settings{Harness: harness}, dir)
		if want := []string{binary, "."}; err != nil || !reflect.DeepEqual(worker, want) {
			t.Fatalf("%s worker Command = %v, %v; want %v", harness, worker, err, want)
		}

		settings := Settings{Harness: harness, Model: "provider/model", Effort: "max", Sandbox: "read-only"}
		got, err = Command(settings, dir, "")
		if err != nil {
			t.Fatalf("%s managed Command error = %v", harness, err)
		}
		config := opencodeConfigArg(t, got)
		if got[3] != binary || got[5] != dir {
			t.Fatalf("%s managed argv = %q", harness, got)
		}
		worker, err = WorkerCommand(settings, dir)
		got[5] = "."
		if err != nil || !reflect.DeepEqual(worker, got) {
			t.Fatalf("%s managed worker Command = %q, %v; want %q", harness, worker, err, got)
		}
		if config["model"] != "provider/model" || config["default_agent"] != "koryphos-worker" {
			t.Fatalf("%s config root = %v", harness, config)
		}
		agent := config["agents"].(map[string]any)["koryphos-worker"].(map[string]any)
		if agent["model"] != "provider/model#max" || agent["mode"] != "primary" {
			t.Fatalf("%s agent = %v", harness, agent)
		}
		rules := agent["permissions"].([]any)
		first := rules[0].(map[string]any)
		if first["action"] != "*" || first["effect"] != "deny" {
			t.Fatalf("%s first permission = %v; want deny-all baseline", harness, first)
		}
		var actions []string
		for _, rule := range rules {
			actions = append(actions, rule.(map[string]any)["action"].(string))
		}
		if slices.Contains(actions, "edit") || slices.Contains(actions, "shell") {
			t.Fatalf("%s read-only permissions allow writes: %v", harness, actions)
		}
		if config["permissions"] == nil {
			t.Fatalf("%s config has no top-level permissions", harness)
		}
	}

	// An embedded #variant alone selects the effort; effort must not fight it.
	got, err := Command(Settings{Harness: "opencode", Model: "provider/model#high"}, dir, "")
	if err != nil {
		t.Fatalf("#variant Command error = %v", err)
	}
	agent := opencodeConfigArg(t, got)["agents"].(map[string]any)["koryphos-worker"].(map[string]any)
	if agent["model"] != "provider/model#high" || agent["permissions"] != nil {
		t.Fatalf("#variant agent = %v", agent)
	}
}

func TestOpenCodeInheritedEffort(t *testing.T) {
	for _, tt := range []struct {
		settings Settings
		want     []string
	}{
		{Settings{Harness: "opencode"}, []string{"model", "effort", "sandbox"}},
		{Settings{Harness: "opencode-native", Model: "provider/model#max"}, []string{"sandbox"}},
		{Settings{Harness: "opencode", Model: "provider/model", Effort: "max", Sandbox: "read-only"}, []string{}},
	} {
		if got := tt.settings.Inherited(); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Inherited(%+v) = %v; want %v", tt.settings, got, tt.want)
		}
	}
}

func TestOpenCodeSettingsFailClosed(t *testing.T) {
	dir, _, project := testConfig(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	for _, harness := range []string{"opencode", "opencode-native"} {
		writeFile(t, filepath.Join(bin, harness), "#!/bin/sh\nexit 99\n", 0700)
		for _, tt := range []struct {
			settings Settings
			want     string
		}{
			{Settings{Harness: harness, Effort: "low"}, "requires model"},
			{Settings{Harness: harness, Model: "provider/model#low", Effort: "high"}, "does not match effort"},
			{Settings{Harness: harness, Model: "modelonly"}, "provider/model"},
			{Settings{Harness: harness, Model: "provider/"}, "provider/model"},
			{Settings{Harness: harness, Sandbox: "plan"}, "sandbox"},
			{Settings{Harness: harness, Sandbox: "acceptEdits"}, "sandbox"},
		} {
			if got, err := Command(tt.settings, dir, ""); got != nil || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Command(%+v) = %v, %v; want %q", tt.settings, got, err, tt.want)
			}
		}
	}
	writeFile(t, project, "[profiles.default]\nharness = 'opencode'\neffort = 'low'\n", 0600)
	if _, err := Resolve(dir, "", Settings{}, Settings{}); err == nil || !strings.Contains(err.Error(), "requires model") {
		t.Errorf("Resolve error = %v; want effort-requires-model error", err)
	}
}

func TestCommandRejectsUnsupportedSettings(t *testing.T) {
	root, _, _ := testConfig(t)
	t.Setenv("PATH", t.TempDir())
	for _, tt := range []struct {
		settings Settings
		message  string
	}{
		{Settings{Harness: "/bin/sh"}, "harness"},
		{Settings{Mode: "exec"}, "report"},
		{Settings{Model: "--sandbox"}, "model"},
		{Settings{Skill: "bad skill"}, "skill"},
		{Settings{Workflow: "/work"}, "workflow"},
		{Settings{Account: "missing"}, "unknown account"},
		{Settings{Effort: "custom"}, "effort"},
		{Settings{Sandbox: "danger-full-access"}, "sandbox"},
		{Settings{Harness: "claude", Mode: "exec"}, "mode"},
		{Settings{Harness: "claude", Speed: "fast"}, "speed"},
		{Settings{Harness: "claude", Sandbox: "workspace-write"}, "permission mode"},
		{Settings{Harness: "opencode", Account: "work"}, "account"},
		{Settings{Harness: "opencode", NativeProfile: "work"}, "native_profile"},
		{Settings{Harness: "opencode", Effort: "low"}, "effort"},
	} {
		if _, err := Command(tt.settings, root, ""); err == nil || !strings.Contains(err.Error(), tt.message) {
			t.Errorf("Command(%+v) error = %v; want %q", tt.settings, err, tt.message)
		}
	}
}

func TestUnavailableHarness(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if _, err := Command(Settings{Harness: "claude"}, dir, ""); err == nil {
		t.Fatal("missing harness accepted")
	}
}

func TestNormalTierOverridesFast(t *testing.T) {
	root, _, _ := testConfig(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	codex := filepath.Join(bin, "codex")
	writeFile(t, codex, "#!/bin/sh\nexit 99\n", 0700)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	writeFile(t, filepath.Join(home, "config.toml"), "service_tier = 'fast'\n", 0600)

	for _, speed := range []string{"", "normal"} {
		settings, err := Resolve(root, "default", Settings{Speed: speed}, Settings{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := Command(settings, root, "")
		want := []string{codex, "-C", root, "--approve-for-me"}
		if speed == "normal" {
			want = append(want, "-c", "service_tier=default")
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("Command with speed %q = %v, %v; want %v", speed, got, err, want)
		}
	}
}

func TestCodexEffortsAndOldConfig(t *testing.T) {
	root, user, _ := testConfig(t)
	for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"} {
		writeFile(t, user, "[profiles.default]\neffort = '"+effort+"'\nspeed = 'fast'\n", 0600)
		got, err := Resolve(root, "", Settings{}, Settings{})
		if err != nil || got.Effort != effort || got.Speed != "fast" {
			t.Errorf("Resolve effort %q = %+v, %v", effort, got, err)
		}
	}
	_, err := Resolve(root, "", Settings{Harness: "claude", Effort: "ultra", Speed: "fast"}, Settings{})
	if err == nil || !strings.Contains(err.Error(), `speed "fast" is Codex-only`) {
		t.Errorf("Resolve Codex-only speed = %v", err)
	}
	writeFile(t, user, "[profiles.default]\nharness = 'claude'\neffort = 'ultra'\n", 0600)
	_, err = Resolve(root, "", Settings{}, Settings{})
	if err == nil || !strings.Contains(err.Error(), `Claude effort "ultra". Accepted values are low, medium, high, xhigh, max`) {
		t.Errorf("Resolve Claude effort = %v", err)
	}
}

func TestClaudeSandboxSuggestions(t *testing.T) {
	root, user, project := testConfig(t)
	const config = "[profiles.review]\nharness = 'claude'\nsandbox = 'workspace-write'"
	writeFile(t, user, config, 0600)
	_, err := Resolve(root, "review", Settings{}, Settings{})
	if err == nil || !strings.HasSuffix(err.Error(), "Accepted values are default, acceptEdits, plan, dontAsk") {
		t.Fatalf("user error = %v", err)
	}
	writeFile(t, project, config, 0600)
	_, err = Resolve(root, "review", Settings{}, Settings{})
	if err == nil || !strings.HasSuffix(err.Error(), "Accepted values are default, plan") {
		t.Fatalf("project error = %v", err)
	}
	got, err := Resolve(root, "review", Settings{Sandbox: "acceptEdits"}, Settings{})
	if err != nil || got.Sandbox != "acceptEdits" {
		t.Fatalf("override = %+v, %v", got, err)
	}
}
