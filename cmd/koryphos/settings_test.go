package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/curedbylethe/koryphos/internal/profile"
)

func TestDryRunSettingsAndErrors(t *testing.T) {
	f := fixture(t, 3)
	userDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos")
	if err := os.MkdirAll(userDir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(userDir, "config.toml"), `[accounts]
team = "/private-team-home"
lab = "/private-lab-home"
[profiles.default]
account = "team"
[profiles.special]
`)
	start := []string{"worker", "start", "run", "task", "-brief", f.brief}
	code, stdout, stderr := invoke(f.terminal, append(start, "-dry-run")...)
	var preview struct {
		DryRun bool `json:"dry_run"`
		profile.Settings
		Inherited []string `json:"inherited"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil || code != 0 || stderr != "" ||
		!preview.DryRun || preview.Account != "team" || strings.Contains(stdout, "/private-") ||
		!reflect.DeepEqual(preview.Inherited, []string{"model", "effort", "speed", "native_profile"}) {
		t.Fatalf("dry run = (%d, %q, %q), parse error %v", code, stdout, stderr, err)
	}

	assertSameError := func(t *testing.T, flags []string, want string) {
		t.Helper()
		args := append(append([]string{}, start...), flags...)
		code, stdout, stderr := invoke(f.terminal, args...)
		dryCode, dryStdout, dryStderr := invoke(f.terminal, append(args, "-dry-run")...)
		if code != 1 || dryCode != code || stdout != "" || dryStdout != "" || stderr != dryStderr ||
			!strings.Contains(stderr, want) || strings.Contains(stderr, "/private-") {
			t.Fatalf("start = (%d, %q, %q), dry run = (%d, %q, %q); want %q", code, stdout, stderr, dryCode, dryStdout, dryStderr, want)
		}
	}
	for _, tt := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"profile", []string{"-profile", "wrong"}, `profile "wrong". Accepted names are default, special`},
		{"account", []string{"-account", "wrong"}, `account alias "wrong". Accepted aliases are lab, team`},
		{"speed", []string{"-speed", "wrong"}, `speed "wrong". Accepted values are normal, fast`},
		{"effort", []string{"-effort", "wrong"}, `effort "wrong". Accepted values are none, minimal, low, medium, high, xhigh, max, ultra`},
		{"Codex-only", []string{"-profile", "special", "-harness", "claude", "-speed", "fast"}, `speed "fast" is Codex-only`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertSameError(t, tt.flags, tt.want)
		})
	}
	project := filepath.Join(f.repo, ".koryphos.toml")
	write(project, "[profiles.default]\nspeed = ''\n")
	assertSameError(t, nil, `speed "" is empty. Remove the key to inherit, or use "normal" for the normal tier`)
	write(project, "[profiles.default]\neffort = ''\n")
	assertSameError(t, nil, `effort "" is empty. Remove the key to inherit`)
}

func TestWorkerCategorySelection(t *testing.T) {
	f := fixture(t, 3)
	userDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "koryphos")
	if err := os.MkdirAll(userDir, 0700); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(userDir, "config.toml")
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const profiles = `[profiles.default]
model = "default-model"
[profiles.reader]
sandbox = "read-only"
model = "user-model"
`
	write(user, profiles)
	project := filepath.Join(f.repo, ".koryphos.toml")
	write(project, `[profiles.reader]
model = "project-model"
[profiles.writer]
model = "writer-model"
`)
	start := []string{"worker", "start", "run", "task", "-brief", f.brief}
	preview := func(t *testing.T, want string, flags ...string) map[string]string {
		t.Helper()
		args := append(append([]string{}, start...), "-dry-run")
		code, stdout, stderr := invoke(f.terminal, append(args, flags...)...)
		if want != "" {
			if code != 1 || stdout != "" || !strings.Contains(stderr, want) {
				t.Fatalf("preview %v = (%d, %q, %q); want %q", flags, code, stdout, stderr, want)
			}
			return nil
		}
		var data map[string]json.RawMessage
		if code != 0 || stderr != "" || json.Unmarshal([]byte(stdout), &data) != nil {
			t.Fatalf("preview %v = (%d, %q, %q)", flags, code, stdout, stderr)
		}
		fields := make(map[string]string)
		for _, key := range []string{"category", "profile", "model", "sandbox"} {
			if raw, ok := data[key]; ok {
				var value string
				if err := json.Unmarshal(raw, &value); err != nil || value == "" {
					t.Fatalf("preview %v: invalid %s: %s", flags, key, raw)
				}
				fields[key] = value
			}
		}
		return fields
	}
	legacy := preview(t, "")
	if _, ok := legacy["category"]; ok || legacy["profile"] != "" || legacy["model"] != "default-model" {
		t.Fatalf("legacy preview = %v", legacy)
	}
	unmapped := preview(t, "", "-category", "review")
	if unmapped["category"] != "review" || unmapped["profile"] != "default" || unmapped["model"] != "default-model" {
		t.Fatalf("unmapped preview = %v", unmapped)
	}
	write(user, profiles+`[categories]
exploration = "reader"
mechanical = "writer"
implementation = "writer"
review = "reader"
research = "reader"
documentation = "writer"
`)
	if got := preview(t, ""); !reflect.DeepEqual(got, legacy) {
		t.Fatalf("preview with no category = %v; want %v", got, legacy)
	}
	for _, tt := range []struct {
		name        string
		flags       []string
		wantProfile string
		wantModel   string
		wantSandbox string
	}{
		{"mapped", []string{"-category", "review"}, "reader", "project-model", "read-only"},
		{"project profile target", []string{"-category", "implementation"}, "writer", "writer-model", "workspace-write"},
		{"explicit default", []string{"-profile", "default", "-category", "review"}, "default", "default-model", "workspace-write"},
		{"explicit named", []string{"-category", "review", "-profile", "writer"}, "writer", "writer-model", "workspace-write"},
		{"worker override", []string{"-category", "review", "-worker-model", "worker-model", "-model", "invocation-model"}, "reader", "worker-model", "read-only"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := preview(t, "", tt.flags...)
			if got["profile"] != tt.wantProfile || got["model"] != tt.wantModel || got["sandbox"] != tt.wantSandbox {
				t.Fatalf("preview = %v; want profile %q, model %q, sandbox %q", got, tt.wantProfile, tt.wantModel, tt.wantSandbox)
			}
		})
	}

	f.terminal.start = blockedTestWorker
	checkWorkerResult(t, f.terminal, attentionExit, "task", "dialog", append(start, "-category", "review")...)
	var saved profile.Settings
	if err := json.Unmarshal(mustTask(t, "task").Config, &saved); err != nil ||
		saved.Category != "review" || saved.Profile != "reader" || saved.Model != "project-model" || saved.Sandbox != "read-only" {
		t.Fatalf("saved settings = %+v, %v", saved, err)
	}
	if got := exportResult(t).Producer.Profile; got != "reader" {
		t.Fatalf("saved producer profile = %q; want reader", got)
	}

	preview(t, `unsupported category "other"`, "-category", "other", "-profile", "default")
	preview(t, "-category requires a task category", "-category=")
	write(user, profiles+"[categories]\nreview = 'missing'\n")
	preview(t, `unknown profile "missing"`, "-category", "review")
	preview(t, "", "-category", "review", "-profile", "default")
	write(project, "[categories]\n")
	preview(t, "categories are user-only")
	write(project, "[profiles.reader]\nsandbox = 'workspace-write'\n")
	write(user, profiles+"[categories]\nreview = 'reader'\n")
	preview(t, "weakens the user sandbox setting", "-category", "review", "-sandbox", "read-only")
}

func TestDoctorProfileOutputAndExit(t *testing.T) {
	f := fixture(t, 3)
	f.terminal.doctor = func() (string, error) { return "fixture transport", nil }
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(f.repo, ".koryphos.toml"), []byte("[profiles.review]\nharness = 'claude'\nmodel = 'sonnet'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		status string
		code   int
		want   string
	}{
		{"true", 0, "ok"},
		{"false", 1, "failed"},
	} {
		executable := filepath.Join(bin, "claude")
		script := "#!/bin/sh\n[ \"$*\" = 'auth status' ] || exit 99\nprintf '%s\\n' '{\"loggedIn\":" + tt.status + ",\"email\":\"private@example.invalid\"}'\nprintf '%s\\n' 'private stderr' >&2\n"
		if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := invoke(f.terminal, "doctor", "-profile", "review")
		var result struct {
			Transport string          `json:"transport"`
			Available map[string]bool `json:"available"`
			profile.CheckResult
		}
		if err := json.Unmarshal([]byte(stdout), &result); code != tt.code || err != nil || strings.Contains(stdout+stderr, "private") ||
			result.Transport != "fixture transport" || !result.Available["claude"] || result.Profile != "review" || result.Settings.Model != "sonnet" ||
			!reflect.DeepEqual(result.Inherited, []string{"effort", "sandbox"}) || len(result.Checks) != 5 || result.Checks[1].Status != tt.want {
			t.Fatalf("doctor = (%d, %q, %q), parse error %v", code, stdout, stderr, err)
		}
	}
	t.Chdir(t.TempDir())
	code, stdout, stderr := invoke(f.terminal, "doctor")
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &fields); err != nil || code != 0 || stderr != "" ||
		len(fields) != 2 || fields["transport"] == nil || fields["available"] == nil {
		t.Fatalf("plain doctor = (%d, %q, %q), parse error %v", code, stdout, stderr, err)
	}
}
