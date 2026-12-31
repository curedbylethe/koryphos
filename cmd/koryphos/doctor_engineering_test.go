package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

func TestDoctorEngineeringMissing(t *testing.T) {
	engineeringFixture(t)
	report := invokeEngineering(t)
	if report.Profile != "" || report.ProfileHarness != "" || report.CodexHomeSource != "ambient_default" ||
		report.AgentsOverrideShadowing || len(report.Warnings) != 0 {
		t.Fatalf("unexpected ambient scope: %+v", report)
	}
	for _, tool := range []string{"engentic", "tokless"} {
		requireEngineeringStatus(t, report.Tools[tool], engineeringMissing)
	}
	requireEngineeringStatus(t, report.Tools["koryphos"], engineeringDetected)
	if !reflect.DeepEqual(report.EngenticWithTools, []string{"rtk", "projectmem", "context-mode", "codegraph"}) {
		t.Fatalf("Engentic subset = %v", report.EngenticWithTools)
	}
	for name, harness := range report.Harnesses {
		t.Run(name, func(t *testing.T) {
			requireEngineeringStatus(t, harness.Launcher, engineeringMissing)
			for _, tool := range engineeringToolIDs {
				want := engineeringMissing
				if name == "opencode-native" || tool == "headroom" && name != "codex" {
					want = engineeringUnverified
				}
				requireEngineeringStatus(t, harness.Capabilities[tool], want)
			}
			if name == "opencode-native" {
				requireEngineeringStatus(t, harness.Capabilities["engentic"], engineeringUnsupported)
			}
		})
	}
}

func TestDoctorEngineeringPartial(t *testing.T) {
	home, bin := engineeringFixture(t)
	// Relative PATH and configuration entries must never cause provider execution
	// or configuration reads in the current repository.
	t.Setenv("PATH", "."+string(os.PathListSeparator)+bin)
	t.Setenv("CLAUDE_CONFIG_DIR", "project")
	t.Setenv("CODEX_HOME", filepath.Join(home, "account"))
	writeEngineeringFixture(t, "tokless", "#!/bin/sh\nexit 99\n", 0700)
	writeEngineeringFixture(t, "project/CLAUDE.md", "## Principles\n", 0600)
	writeEngineeringFixture(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexit 99\n", 0700)
	writeEngineeringFixture(t, filepath.Join(home, ".codex", "AGENTS.md"), "## Principles\n", 0600)
	writeEngineeringFixture(t, filepath.Join(home, "account", "config.toml"), "[mcp_servers.codegraph\n", 0600)
	writeEngineeringFixture(t, filepath.Join(home, "account", "AGENTS.md"), "## Principles\n", 0600)
	writeEngineeringFixture(t, filepath.Join(home, "account", "AGENTS.override.md"), "account guidance\n", 0600)
	if err := syscall.Mkfifo(filepath.Join(home, "account", "hooks.json"), 0600); err != nil {
		t.Fatal(err)
	}
	report := invokeEngineering(t)
	if report.CodexHomeSource != "env_codex_home" || !report.AgentsOverrideShadowing ||
		len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "AGENTS.override.md takes precedence and shadows AGENTS.md") {
		t.Fatalf("unexpected override scope: %+v", report)
	}
	requireEngineeringStatus(t, report.Tools["tokless"], engineeringUnverified)
	codex := report.Harnesses["codex"]
	requireEngineeringStatus(t, codex.Launcher, engineeringDetected)
	requireEngineeringStatus(t, codex.Capabilities["codegraph"], engineeringUnverified)
	requireEngineeringStatus(t, codex.Capabilities["rtk"], engineeringUnverified)
	requireEngineeringStatus(t, codex.Capabilities["principles"], engineeringMissing)
	requireEngineeringStatus(t, report.Harnesses["claude"].Capabilities["principles"], engineeringUnverified)
}

func TestDoctorEngineeringExistingReadOnly(t *testing.T) {
	home, bin := engineeringFixture(t)
	t.Setenv("CODEX_HOME", filepath.Join(home, "selected-codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "selected-claude"))
	t.Setenv("OPENCODE_CONFIG_DIR_V2", filepath.Join(home, "selected-v2"))
	script := "#!/bin/sh\nprintf launched > \"" + filepath.Join(home, "executed") + "\"\n"
	for _, executable := range []string{"engentic", "tokless", "codex", "claude", "opencode", "opencode2", "opencode-native", "agy"} {
		writeEngineeringFixture(t, filepath.Join(bin, executable), script, 0700)
	}
	files := map[string]string{
		"selected-codex/config.toml": `model_provider="headroom"
[model_providers.headroom]
base_url = "http://127.0.0.1:9999/v1"
[mcp_servers.projectmem]
command = "tokless"
args = []
[mcp_servers.codegraph]
command = "codegraph"
[mcp_servers.context_mode]
command = "context-mode"
`,
		"selected-codex/hooks.json":     `{"hooks":{"PreToolUse":[{"hooks":[{"command":"'/a bin/tokless' rtk-hook codex"}]}]}}`,
		"selected-codex/AGENTS.md":      "<!-- engentic:managed-rules:start -->\ninternal fixture\n<!-- engentic:managed-rules:end -->\n## Principles\n\nBehavioral guidelines.\n\n### 1. Think Before Coding\n\n## Build Discipline (ponytail)\n## Response Style (caveman)\n",
		"selected-codex/auth.json":      `{"secret":"private-fixture-value"}`,
		"selected-claude/settings.json": `{"hooks":{"PreToolUse":[{"hooks":[{"command":"rtk hook"}]}]}}`,
		"selected-claude/.claude.json":  `{"mcpServers":{"projectmem":{"command":"pjm","args":[]},"codegraph":{"command":"codegraph","enabled":false}}}`,
		"selected-v2/opencode2.jsonc": `{
			// The URL is quoted data, and the final commas are JSONC syntax.
			"$schema":"https://example.invalid/config.json",
			"plugins":["context-mode@1.2",],
			"mcp":{"servers":{"codegraph":{"type":"local","command":["codegraph"]}}},
		}`,
		"selected-v2/plugins/tokless-rtk-v2.ts": "TOKLESS_BIN; rtk-rewrite",
		".gemini/config/mcp_config.json":        `{"mcpServers":{"context-mode":{"command":"context-mode","args":["--stdio",""]}}}`,
		".gemini/config/hooks.json":             `{"rtk":{"PreToolUse":[{"hooks":[{"command":"tokless rtk-hook agy"}]}]}}`,
		".config/koryphos/config.toml": `[accounts]
other = "private-fixture-value"
`,
		".config/opencode/opencode.json":     `{"mcp":{"codegraph":{"type":"remote","url":"https://example.invalid/mcp"}}}`,
		"Library/LaunchAgents/tokless.plist": "login fixture",
	}
	for name, content := range files {
		writeEngineeringFixture(t, filepath.Join(home, name), content, 0600)
	}
	before := engineeringSnapshot(t, home)
	report := invokeEngineering(t)
	if after := engineeringSnapshot(t, home); !reflect.DeepEqual(before, after) {
		t.Fatal("doctor modified the fixture tree")
	}
	for _, tool := range []string{"engentic", "tokless"} {
		requireEngineeringStatus(t, report.Tools[tool], engineeringDetected)
	}
	codex := report.Harnesses["codex"]
	requireEngineeringStatus(t, codex.Capabilities["engentic"], engineeringDetected)
	for _, tool := range engineeringToolIDs {
		requireEngineeringStatus(t, codex.Capabilities[tool], engineeringDetected)
	}
	claude := report.Harnesses["claude"]
	requireEngineeringStatus(t, claude.Capabilities["projectmem"], engineeringDetected)
	requireEngineeringStatus(t, claude.Capabilities["codegraph"], engineeringMissing)
	requireEngineeringStatus(t, claude.Capabilities["rtk"], engineeringDetected)
	v2 := report.Harnesses["opencode2"]
	for _, tool := range []string{"context-mode", "codegraph", "rtk"} {
		requireEngineeringStatus(t, v2.Capabilities[tool], engineeringDetected)
	}
	requireEngineeringStatus(t, report.Harnesses["opencode"].Capabilities["rtk"], engineeringMissing)
	requireEngineeringStatus(t, report.Harnesses["opencode"].Capabilities["codegraph"], engineeringDetected)
	native := report.Harnesses["opencode-native"]
	requireEngineeringStatus(t, native.Launcher, engineeringDetected)
	requireEngineeringStatus(t, native.Capabilities["engentic"], engineeringUnsupported)
	for _, tool := range engineeringToolIDs {
		requireEngineeringStatus(t, native.Capabilities[tool], engineeringUnverified)
	}
	agy := report.Harnesses["antigravity"]
	requireEngineeringStatus(t, agy.Capabilities["context-mode"], engineeringDetected)
	requireEngineeringStatus(t, agy.Capabilities["rtk"], engineeringDetected)
	if agy.EngenticWithToolsTarget != "" || v2.EngenticWithToolsTarget != "opencode" {
		t.Fatalf("Engentic targets: agy=%q opencode2=%q", agy.EngenticWithToolsTarget, v2.EngenticWithToolsTarget)
	}
}

func TestDoctorEngineeringUnverifiedEvidence(t *testing.T) {
	tests := []struct {
		name, path, body, harness, tool string
	}{
		{"missing transport", ".codex/config.toml", "[mcp_servers.codegraph]\nenabled = true\n", "codex", "codegraph"},
		{"wrong transport", ".claude.json", `{"mcpServers":{"projectmem":{"type":"http","command":"pjm"}}}`, "claude", "projectmem"},
		{"unknown transport", ".config/opencode/opencode.jsonc", `{"mcp":{"context_mode":{"type":"local","command":"context-mode"}}}`, "opencode", "context-mode"},
		{"numeric Claude arg", ".claude.json", `{"mcpServers":{"projectmem":{"command":"pjm","args":[42]}}}`, "claude", "projectmem"},
		{"numeric Codex arg", ".codex/config.toml", "[mcp_servers.projectmem]\ncommand = \"pjm\"\nargs = [42]\n", "codex", "projectmem"},
		{"NUL Antigravity arg", ".gemini/config/mcp_config.json", `{"mcpServers":{"projectmem":{"command":"pjm","args":["a\u0000b"]}}}`, "antigravity", "projectmem"},
		{"null args", ".claude.json", `{"mcpServers":{"projectmem":{"command":"pjm","args":null}}}`, "claude", "projectmem"},
		{"scalar args", ".claude.json", `{"mcpServers":{"projectmem":{"command":"pjm","args":"--stdio"}}}`, "claude", "projectmem"},
		{"remote with local args", ".claude.json", `{"mcpServers":{"projectmem":{"type":"http","url":"https://example.invalid/mcp","args":[]}}}`, "claude", "projectmem"},
		{"OpenCode second argument source", ".config/opencode/opencode.jsonc", `{"mcp":{"projectmem":{"type":"local","command":["pjm"],"args":["--stdio"]}}}`, "opencode", "projectmem"},
		{"null OpenCode command element", ".config/opencode/opencode.jsonc", `{"mcp":{"projectmem":{"type":"local","command":["pjm",null]}}}`, "opencode", "projectmem"},
		{"unrelated principles", ".codex/AGENTS.md", "## Principles\nPersonal guidance\n## Other\n### 1. Think Before Coding\n", "codex", "principles"},
		{"reversed markers", ".codex/AGENTS.md", "<!-- engentic:managed-rules:end -->\n<!-- engentic:managed-rules:start -->\n", "codex", "engentic"},
		{"empty markers", ".codex/AGENTS.md", "<!-- engentic:managed-rules:start -->\n \n<!-- engentic:managed-rules:end -->\n", "codex", "engentic"},
		{"duplicate markers", ".codex/AGENTS.md", "<!-- engentic:managed-rules:start -->\n<!-- engentic:managed-rules:start -->\nrules\n<!-- engentic:managed-rules:end -->\n", "codex", "engentic"},
		{"quoted echo", ".codex/hooks.json", `{"hooks":{"PreToolUse":[{"hooks":[{"command":"\"echo\" \"/usr/local/bin/tokless\" rtk-hook codex"}]}]}}`, "codex", "rtk"},
		{"shell separator", ".codex/hooks.json", `{"hooks":{"PreToolUse":[{"hooks":[{"command":"exit;/usr/local/bin/tokless rtk-hook codex"}]}]}}`, "codex", "rtk"},
		{"malformed object", ".config/opencode/opencode.jsonc", `{"plugins":["context-mode"],"mcp":{,}}`, "opencode", "context-mode"},
		{"malformed array", ".config/opencode/opencode.jsonc", `{"plugins":["context-mode"],"other":[ /* empty */ ,]}`, "opencode", "context-mode"},
		{"repeated comma", ".config/opencode/opencode.jsonc", `{"plugins":["context-mode",,]}`, "opencode", "context-mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home, _ := engineeringFixture(t)
			writeEngineeringFixture(t, filepath.Join(home, tt.path), tt.body, 0600)
			report := invokeEngineering(t)
			requireEngineeringStatus(t, report.Harnesses[tt.harness].Capabilities[tt.tool], engineeringUnverified)
		})
	}
}

func TestDoctorEngineeringFlags(t *testing.T) {
	engineeringFixture(t)
	code, stdout, stderr := invoke(terminalAPI{}, "doctor", "-h")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "-engineering") {
		t.Fatalf("help = (%d, %q, %q)", code, stdout, stderr)
	}
	terminal := terminalAPI{doctor: func() (string, error) { return "fixture transport", nil }}
	plainCode, plainOut, plainErr := invoke(terminal, "doctor")
	code, stdout, stderr = invoke(terminal, "doctor", "-engineering=false")
	if code != plainCode || stdout != plainOut || stderr != plainErr || code != 0 {
		t.Fatalf("disabled flag = (%d, %q, %q), plain = (%d, %q, %q)", code, stdout, stderr, plainCode, plainOut, plainErr)
	}
}

func TestDoctorEngineeringProfiles(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	home, bin := engineeringFixture(t)
	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	sentinel := t.TempDir()
	t.Setenv("GIT_DIR", sentinel)
	cmd := exec.Command("git", "init")
	cmd.Env = []string{}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s (%v)", out, err)
	}
	entries, err := os.ReadDir(sentinel)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("git init wrote into the external GIT_DIR: %v", entries)
	}
	a, b := filepath.Join(home, "a"), filepath.Join(home, "other", "b")
	link, target := filepath.Join(home, "alias"), filepath.Join(home, "other", "child")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", link+"/../.config")
	config := filepath.Join(home, "other", ".config", "koryphos", "config.toml")
	writeEngineeringFixture(t, config,
		fmt.Sprintf(`[accounts]
alpha = %q
beta = %q
[profiles.first]
account = "alpha"
[profiles.second]
account = "beta"
`, a, link+"/../b"), 0600)
	writeEngineeringFixture(t, ".koryphos.toml", "[profiles.native]\nharness = \"opencode-native\"\n", 0600)
	writeEngineeringFixture(t, filepath.Join(a, "config.toml"), "[mcp_servers.context_mode]\ncommand = \"private-fixture-value\"\n", 0600)
	writeEngineeringFixture(t, filepath.Join(a, "AGENTS.md"), "## Build Discipline (ponytail)\n", 0600)
	writeEngineeringFixture(t, filepath.Join(a, "AGENTS.override.md"), " \t\n", 0600)
	writeEngineeringFixture(t, filepath.Join(b, "hooks.json"), `{"hooks":{"PreToolUse":[{"hooks":[{"command":"tokless rtk-hook codex"}]}]}}`, 0600)
	writeEngineeringFixture(t, filepath.Join(b, "AGENTS.md"), "## Build Discipline (ponytail)\n", 0600)
	writeEngineeringFixture(t, filepath.Join(b, "AGENTS.override.md"), "private-fixture-value\n", 0600)
	writeEngineeringFixture(t, filepath.Join(home, ".codex", "config.toml"), "[mcp_servers.codegraph]\ncommand = \"codegraph\"\n", 0600)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))

	before := engineeringSnapshot(t, home)
	ambient := invokeEngineering(t)
	first := invokeEngineering(t, "-profile", "first")
	second := invokeEngineering(t, "-profile", "second")
	native := invokeEngineering(t, "-profile", "native")
	if after := engineeringSnapshot(t, home); !reflect.DeepEqual(before, after) {
		t.Fatal("profile-scoped doctor modified the fixture tree")
	}
	for _, report := range []engineeringReport{first, second} {
		if report.ProfileHarness != "codex" || report.CodexHomeSource != "profile_account" {
			t.Fatalf("unexpected account scope: %+v", report)
		}
	}
	if first.AgentsOverrideShadowing || len(first.Warnings) != 0 || !second.AgentsOverrideShadowing ||
		len(second.Warnings) != 1 || !strings.Contains(second.Warnings[0], "shadows AGENTS.md") {
		t.Fatalf("unexpected override evidence for first and second profiles: %+v, %+v", first, second)
	}
	if first.Profile != "first" || second.Profile != "second" {
		t.Fatalf("profile names = %q and %q", first.Profile, second.Profile)
	}
	requireEngineeringStatus(t, first.Harnesses["codex"].Capabilities["context-mode"], engineeringDetected)
	requireEngineeringStatus(t, first.Harnesses["codex"].Capabilities["ponytail"], engineeringDetected)
	requireEngineeringStatus(t, first.Harnesses["codex"].Capabilities["rtk"], engineeringMissing)
	requireEngineeringStatus(t, second.Harnesses["codex"].Capabilities["context-mode"], engineeringMissing)
	requireEngineeringStatus(t, second.Harnesses["codex"].Capabilities["ponytail"], engineeringMissing)
	requireEngineeringStatus(t, second.Harnesses["codex"].Capabilities["rtk"], engineeringDetected)
	requireEngineeringStatus(t, ambient.Harnesses["codex"].Capabilities["codegraph"], engineeringDetected)
	requireEngineeringStatus(t, first.Harnesses["codex"].Capabilities["codegraph"], engineeringMissing)
	requireEngineeringStatus(t, second.Harnesses["codex"].Capabilities["codegraph"], engineeringMissing)
	if native.Profile != "native" || native.ProfileHarness != "opencode-native" || native.CodexHomeSource != "env_codex_home" ||
		!strings.Contains(native.Scope, "Codex row shows ambient evidence") || !reflect.DeepEqual(native.Harnesses, ambient.Harnesses) {
		t.Fatalf("unexpected non-Codex profile scope: %+v", native)
	}

	t.Setenv("CODEX_HOME", a)
	ambient = invokeEngineering(t)
	if ambient.CodexHomeSource != "env_codex_home" || !reflect.DeepEqual(ambient.Harnesses, first.Harnesses) {
		t.Fatal("ambient CODEX_HOME and the first profile produced different harness evidence")
	}

	t.Setenv("CODEX_HOME", "")
	ambient = invokeEngineering(t)
	defaultProfile := invokeEngineering(t, "-profile", "")
	if defaultProfile.Profile != "default" || defaultProfile.ProfileHarness != "codex" ||
		defaultProfile.CodexHomeSource != "ambient_default" || !reflect.DeepEqual(defaultProfile.Harnesses, ambient.Harnesses) {
		t.Fatalf("unexpected default profile scope: %+v", defaultProfile)
	}
	requireEngineeringStatus(t, ambient.Harnesses["codex"].Capabilities["codegraph"], engineeringDetected)

	t.Run("inherited paths through symlink", func(t *testing.T) {
		writeEngineeringFixture(t, filepath.Join(home, "b", "config.toml"), "[mcp_servers.context_mode]\ncommand = \"context-mode\"\n", 0600)
		writeEngineeringFixture(t, filepath.Join(b, "config.toml"), "[mcp_servers.codegraph]\ncommand = \"codegraph\"\n", 0600)
		writeEngineeringFixture(t, filepath.Join(b, "AGENTS.override.md"), "## Response Style (caveman)\n", 0600)
		writeEngineeringFixture(t, filepath.Join(b, ".claude.json"), `{"mcpServers":{"projectmem":{"command":"pjm"}}}`, 0600)
		writeEngineeringFixture(t, filepath.Join(b, "settings.json"), `{"hooks":{"PreToolUse":[{"hooks":[{"command":"rtk hook"}]}]}}`, 0600)
		writeEngineeringFixture(t, filepath.Join(b, "CLAUDE.md"), "## Response Style (caveman)\n", 0600)
		writeEngineeringFixture(t, filepath.Join(b, "opencode", "AGENTS.md"), "## Response Style (caveman)\n", 0600)
		writeEngineeringFixture(t, filepath.Join(b, "opencode", "opencode.json"), `{"plugin":["context-mode"]}`, 0600)
		writeEngineeringFixture(t, filepath.Join(b, "opencode2", "plugins", "tokless-rtk-v2.ts"), "TOKLESS_BIN; rtk-rewrite", 0600)
		inherited := link + "/../b"
		t.Setenv("CODEX_HOME", inherited)
		t.Setenv("CLAUDE_CONFIG_DIR", inherited+"///")
		t.Setenv("XDG_CONFIG_HOME", inherited)
		t.Setenv("OPENCODE_CONFIG_DIR_V2", inherited+"/opencode2")
		report := invokeEngineering(t, "-profile", "default")
		if report.ProfileHarness != "codex" || report.CodexHomeSource != "env_codex_home" ||
			!report.AgentsOverrideShadowing || len(report.Warnings) != 1 {
			t.Fatalf("unexpected inherited scope: %+v", report)
		}
		codex := report.Harnesses["codex"].Capabilities
		requireEngineeringStatus(t, codex["rtk"], engineeringDetected)
		requireEngineeringStatus(t, codex["caveman"], engineeringDetected)
		requireEngineeringStatus(t, codex["ponytail"], engineeringMissing)
		requireEngineeringStatus(t, codex["codegraph"], engineeringDetected)
		requireEngineeringStatus(t, codex["context-mode"], engineeringMissing)
		claude := report.Harnesses["claude"].Capabilities
		requireEngineeringStatus(t, claude["projectmem"], engineeringDetected)
		requireEngineeringStatus(t, claude["rtk"], engineeringDetected)
		requireEngineeringStatus(t, claude["caveman"], engineeringDetected)
		requireEngineeringStatus(t, report.Harnesses["opencode"].Capabilities["caveman"], engineeringDetected)
		requireEngineeringStatus(t, report.Harnesses["opencode"].Capabilities["context-mode"], engineeringDetected)
		requireEngineeringStatus(t, report.Harnesses["opencode2"].Capabilities["rtk"], engineeringDetected)

		t.Setenv("OPENCODE_CONFIG_DIR", inherited+"/opencode")
		explicit := invokeEngineering(t, "-profile", "default")
		if !reflect.DeepEqual(explicit.Harnesses["opencode"], report.Harnesses["opencode"]) {
			t.Fatal("explicit OpenCode directory and XDG fallback produced different evidence")
		}
	})

	t.Run("default user config through symlink", func(t *testing.T) {
		t.Setenv("HOME", link+"/..")
		t.Setenv("XDG_CONFIG_HOME", "")
		report := invokeEngineering(t, "-profile", "second")
		requireEngineeringStatus(t, report.Harnesses["codex"].Capabilities["rtk"], engineeringDetected)
	})

	code, stdout, stderr := invoke(terminalAPI{}, "doctor", "-engineering", "-profile", "nonexistent")
	if code != 1 || stdout != "" || !strings.Contains(stderr, `unknown profile "nonexistent"`) {
		t.Fatalf("unknown profile = (%d, %q, %q)", code, stdout, stderr)
	}
	writeEngineeringFixture(t, config,
		"[profiles.example]\nharness = \"private-fixture-value\"\n", 0600)
	code, stdout, stderr = invoke(terminalAPI{}, "doctor", "-engineering", "-profile", "example")
	if code != 1 || stdout != "" || !strings.Contains(stderr, "could not resolve profile") ||
		strings.Contains(stderr, "private-fixture-value") || strings.Contains(stderr, home) {
		t.Fatalf("invalid profile config = (%d, %q, %q)", code, stdout, stderr)
	}
}

func engineeringFixture(t *testing.T) (string, string) {
	t.Helper()
	home, bin := t.TempDir(), t.TempDir()
	t.Chdir(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	for _, env := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG_DIR_V2"} {
		t.Setenv(env, "")
	}
	return home, bin
}

func invokeEngineering(t *testing.T, args ...string) engineeringReport {
	t.Helper()
	code, stdout, stderr := invoke(terminalAPI{}, append([]string{"doctor", "-engineering"}, args...)...)
	var report engineeringReport
	if err := json.Unmarshal([]byte(stdout), &report); code != 0 || stderr != "" || err != nil || report.RuntimeProbed ||
		len(report.Tools) != 3 || len(report.Harnesses) != 6 || strings.Contains(stdout, "private-fixture-value") ||
		strings.Contains(stdout, os.Getenv("HOME")) || !strings.Contains(stdout, `"runtime_probed":false`) ||
		!strings.Contains(report.Scope, "Context-Mode schema compatibility or service health") {
		t.Fatalf("engineering doctor = (%d, %q, %q), parse error %v", code, stdout, stderr, err)
	}
	return report
}

func requireEngineeringStatus(t *testing.T, item engineeringCheck, want string) {
	t.Helper()
	if item.Status != want || item.Detail == "" {
		t.Fatalf("check = %+v, want status %q with detail", item, want)
	}
}

func writeEngineeringFixture(t *testing.T, path, body string, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func engineeringSnapshot(t *testing.T, home string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			snapshot[path] = ""
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			snapshot[path] = target
			return err
		}
		body, err := os.ReadFile(path)
		snapshot[path] = string(body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}
