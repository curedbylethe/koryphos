package profile

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const neon = "gemini-4-neon-xhigh"

func TestAntigravityProfileAndCommand(t *testing.T) {
	root, user, project := testConfig(t)
	writeFile(t, user, "[profiles.neon]\nharness = 'antigravity'\nmodel = 'user-model'\n", 0600)
	writeFile(t, project, "[profiles.neon]\nmodel = 'project-model'\nconcurrency = 6\n", 0600)
	s, err := Resolve(root, "neon", Settings{Model: "invocation-model"}, Settings{Model: neon})
	want := Settings{Harness: "antigravity", Model: neon, Sandbox: "plan", Mode: "interactive", Placement: "tab", Concurrency: 6}
	if err != nil || s != want {
		t.Fatalf("Resolve = %+v, %v; want %+v", s, err, want)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	agy := filepath.Join(bin, "agy")
	writeFile(t, agy, "#!/bin/sh\nexit 99\n", 0700)
	got, err := Command(s, root, "", "/should-not-install-a-hook")
	args := []string{agy, "--no-server", "--model", neon, "--mode", "plan",
		"--settings", `{"agentViewOnStart":false,"toolPermission":"request-review","artifactReviewPolicy":"asks-for-review"}`}
	if err != nil || !slices.Equal(got, args) {
		t.Fatalf("Command = %q, %v; want %q", got, err, args)
	}
}

func TestAntigravityInvalidSettings(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  Settings
		want string
	}{
		{"missing model", Settings{}, "explicit model ID"},
		{"mode", Settings{Mode: "exec"}, "Accepted values are interactive"},
		{"read-only", Settings{Sandbox: "read-only"}, "Accepted values are plan"},
		{"automatic edits", Settings{Sandbox: "acceptEdits"}, "Accepted values are plan"},
		{"effort", Settings{Effort: "high"}, "model ID with the desired effort"},
		{"speed", Settings{Speed: "fast"}, "Codex-only"},
		{"account", Settings{Account: "team"}, "Codex-only"},
		{"native profile", Settings{NativeProfile: "team"}, "Codex-only"},
		{"flag as model", Settings{Model: "--continue"}, "invalid model"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, _, project := testConfig(t)
			writeFile(t, project, "[profiles.neon]\nharness = 'antigravity'\n", 0600)
			if tt.name != "missing model" && tt.set.Model == "" {
				tt.set.Model = neon
			}
			if _, err := Resolve(root, "neon", Settings{}, tt.set); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Resolve error = %v; want %q", err, tt.want)
			}
		})
	}
}

func TestAntigravityDoctorCatalog(t *testing.T) {
	root, _, project := testConfig(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	writeFile(t, project, "[profiles.neon]\nharness = 'antigravity'\nmodel = '"+neon+"'\n", 0600)
	for _, tt := range []struct {
		name, catalog, want string
	}{
		{"exact ID", `{"status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"gemini-4-neon-xhigh"}]}}}`, "ok"},
		{"label and prefix", `{"status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"gemini-4-neon-xhigh-extra","label":"gemini-4-neon-xhigh"}]}}}`, "failed"},
		{"unrecognized", neon, "failed"},
		{"error envelope", `{"status":"ERROR","command":{"name":"models","data":{"models":[{"id":"gemini-4-neon-xhigh"}]}}}`, "failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writeFile(t, filepath.Join(bin, "agy"), `#!/bin/sh
case "$*" in
  'login --status') exit 0 ;;
  '--no-server --output-format json models') printf '%s\n' '`+tt.catalog+`' ;;
  *) exit 99 ;;
esac
`, 0700)
			result, err := CheckProfile(context.Background(), root, "neon")
			if err != nil {
				t.Fatal(err)
			}
			assertChecks(t, result, []string{"ok", "ok", tt.want, "unverified", "unverified"})
		})
	}
}
