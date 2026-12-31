package profile

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testCodexCatalog = `{"models":[{"slug":"chosen","supported_reasoning_levels":[{"effort":"high","description":"private description"}],"additional_speed_tiers":["fast"]},{"slug":"slow-model","supported_reasoning_levels":[],"additional_speed_tiers":[]}]}`

func TestCodexProfileChecks(t *testing.T) {
	for _, tt := range []struct {
		name, model, effort, speed, catalog, login string
		want                                       []string
	}{
		{"known", "chosen", "high", "fast", testCodexCatalog, "0", []string{"ok", "ok", "ok", "ok", "ok"}},
		{"normal", "slow-model", "high", "normal", testCodexCatalog, "0", []string{"ok", "ok", "ok", "failed", "ok"}},
		{"unsupported effort and speed", "slow-model", "ultra", "fast", testCodexCatalog, "0", []string{"ok", "ok", "ok", "failed", "failed"}},
		{"unknown model", "absent", "high", "fast", testCodexCatalog, "0", []string{"ok", "ok", "failed", "unverified", "unverified"}},
		{"unknown catalog shape", "chosen", "high", "fast", `{"models":[{"name":"chosen"}]}`, "0", []string{"ok", "ok", "unverified", "unverified", "unverified"}},
		{"missing model metadata", "chosen", "high", "fast", `{"models":[{"slug":"chosen"}]}`, "0", []string{"ok", "ok", "ok", "unverified", "unverified"}},
		{"missing catalog command", "chosen", "high", "fast", "", "0", []string{"ok", "ok", "unverified", "unverified", "unverified"}},
		{"failing catalog command", "chosen", "high", "fast", "fail", "0", []string{"ok", "ok", "unverified", "unverified", "unverified"}},
		{"signed out", "chosen", "high", "fast", testCodexCatalog, "1", []string{"ok", "failed", "ok", "ok", "ok"}},
		{"login status error", "chosen", "high", "fast", testCodexCatalog, "2", []string{"ok", "failed", "ok", "ok", "ok"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, user, project := testConfig(t)
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			t.Setenv("CODEX_HOME", "/unselected-home")
			writeFile(t, user, "[accounts]\nwork = '/private-account-home'\n[profiles.check]\naccount = 'work'\n", 0600)
			writeFile(t, project, fmt.Sprintf("[profiles.check]\nmodel = '%s'\neffort = '%s'\nspeed = '%s'\n", tt.model, tt.effort, tt.speed), 0600)
			catalog := "exit 2"
			if tt.catalog == "fail" {
				catalog = fmt.Sprintf("printf '%%s\\n' '%s'; exit 3", testCodexCatalog)
			} else if tt.catalog != "" {
				catalog = fmt.Sprintf("printf '%%s\\n' '%s'", tt.catalog)
			}
			writeFile(t, filepath.Join(bin, "codex"), fmt.Sprintf(`#!/bin/sh
[ "$CODEX_HOME" = /private-account-home ] || exit 98
case "$*" in
    "login status") printf 'private login output\n'; printf 'private login stderr\n' >&2; exit %s ;;
    "debug models") %s ;;
    *) exit 99 ;;
esac
`, tt.login, catalog), 0700)
			result, err := CheckProfile(context.Background(), root, "check")
			if err != nil {
				t.Fatal(err)
			}
			assertChecks(t, result, tt.want)
			if tt.login != "0" && result.Checks[1].Detail != "Codex login status failed" {
				t.Errorf("login detail = %q; want neutral failure detail", result.Checks[1].Detail)
			}
			if result.Settings.Account != "work" || !reflect.DeepEqual(result.Inherited, []string{"native_profile"}) {
				t.Fatalf("unexpected settings or inheritance: %+v", result)
			}
			data, err := json.Marshal(result)
			if err != nil || strings.Contains(string(data), "private") {
				t.Fatalf("unexpected output %s: %v", data, err)
			}
		})
	}
}

func TestCodexCatalogTimeout(t *testing.T) {
	bin := t.TempDir()
	codex := filepath.Join(bin, "codex")
	writeFile(t, codex, `#!/bin/sh
[ "$*" = "debug models" ] || exit 99
while :; do :; done
`, 0700)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	model, effort, speed := codexModelChecks(ctx, bin, codex, "", Settings{Model: "chosen", Effort: "high", Speed: "fast"})
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("expected the catalog to reach the deadline, got %v", ctx.Err())
	}
	for _, check := range []Check{model, effort, speed} {
		if check.Status != "unverified" {
			t.Errorf("timeout check = %+v", check)
		}
	}
}

func TestClaudeAndOpenCodeProfileChecks(t *testing.T) {
	root, _, project := testConfig(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	for _, tt := range []struct {
		answer, exit, want, sandbox string
		inherited                   []string
	}{
		{`{"loggedIn":true,"email":"private@example.invalid"}`, "0", "ok", "", []string{"model", "sandbox"}},
		{`{"loggedIn":false,"email":"private@example.invalid"}`, "1", "failed", "", []string{"model", "sandbox"}},
		{`{"email":"private@example.invalid"}`, "0", "unverified", "sandbox = 'plan'\n", []string{"model"}},
	} {
		writeFile(t, filepath.Join(bin, "claude"), fmt.Sprintf("#!/bin/sh\n[ \"$*\" = 'auth status' ] || exit 99\nprintf '%%s\\n' '%s'\nexit %s\n", tt.answer, tt.exit), 0700)
		writeFile(t, project, "[profiles.default]\nharness = 'claude'\neffort = 'high'\n"+tt.sandbox, 0600)
		result, err := CheckProfile(context.Background(), root, "")
		if err != nil {
			t.Fatal(err)
		}
		assertChecks(t, result, []string{"ok", tt.want, "unverified", "unverified", "unverified"})
		if !reflect.DeepEqual(result.Inherited, tt.inherited) || result.Checks[2].Detail != "inherited from the harness" {
			t.Fatalf("unexpected inheritance: %+v", result)
		}
		data, err := json.Marshal(result)
		if err != nil || strings.Contains(string(data), "private") {
			t.Fatalf("unexpected output %s: %v", data, err)
		}
	}
	writeFile(t, filepath.Join(bin, "opencode"), "#!/missing-interpreter\n", 0700)
	writeFile(t, project, "[profiles.default]\nharness = 'opencode'\n", 0600)
	result, err := CheckProfile(context.Background(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	assertChecks(t, result, []string{"ok", "unverified", "unverified", "unverified", "unverified"})
	if want := []string{"model", "effort", "sandbox"}; !reflect.DeepEqual(result.Inherited, want) {
		t.Fatalf("inherited = %v; want %v", result.Inherited, want)
	}
}

func TestOpenCodeProfileChecks(t *testing.T) {
	root, _, project := testConfig(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	writeFile(t, filepath.Join(bin, "opencode-native"), `#!/bin/sh
case "$1" in
auth) printf 'OpenCode Default  api-key  stored\n' ;;
models) printf 'provider/model\nother/model\n' ;;
*) exit 99 ;;
esac
`, 0700)
	writeFile(t, project, "[profiles.default]\nharness = 'opencode-native'\nmodel = 'provider/model'\neffort = 'max'\nsandbox = 'read-only'\n", 0600)
	result, err := CheckProfile(context.Background(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	assertChecks(t, result, []string{"ok", "ok", "ok", "unverified", "unverified"})
	if len(result.Inherited) != 0 {
		t.Fatalf("inherited = %v; want none", result.Inherited)
	}
	if !strings.Contains(result.Checks[3].Detail, "validates variant") {
		t.Fatalf("effort detail = %q; want launch-validation wording", result.Checks[3].Detail)
	}

	writeFile(t, project, "[profiles.default]\nharness = 'opencode-native'\nmodel = 'provider/absent'\neffort = 'max'\n", 0600)
	result, err = CheckProfile(context.Background(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	assertChecks(t, result, []string{"ok", "ok", "failed", "unverified", "unverified"})
}

func TestProfileCheckMissingExecutable(t *testing.T) {
	root, _, _ := testConfig(t)
	t.Setenv("PATH", t.TempDir())
	result, err := CheckProfile(context.Background(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	assertChecks(t, result, []string{"failed", "unverified", "unverified", "unverified", "unverified"})
	if quota := result.AccountQuota; quota == nil || quota.Scope != "account_quota" ||
		quota.Status != "unavailable" || quota.Reason != "executable_missing" || quota.Source != "" || len(quota.Groups) != 0 {
		t.Fatalf("missing executable quota = %+v", quota)
	}
	want := []string{"model", "effort", "speed", "account", "native_profile"}
	if !reflect.DeepEqual(result.Inherited, want) {
		t.Fatalf("inherited = %v; want %v", result.Inherited, want)
	}
	for _, i := range []int{2, 3, 4} {
		if result.Checks[i].Detail != "inherited from the harness" {
			t.Errorf("check %v did not report inheritance", result.Checks[i])
		}
	}
}

func assertChecks(t *testing.T, result CheckResult, want []string) {
	t.Helper()
	names := []string{"executable", "login", "model", "effort", "speed"}
	if len(result.Checks) != len(names) {
		t.Fatalf("checks = %+v", result.Checks)
	}
	for i, check := range result.Checks {
		if check.Name != names[i] || check.Status != want[i] || check.Detail == "" {
			t.Errorf("check %d = %+v; want %s %s with detail", i, check, names[i], want[i])
		}
	}
}
