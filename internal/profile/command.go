package profile

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"
)

func (s Settings) withHarnessDefaults() Settings {
	if s.Harness == "" {
		s.Harness = "codex"
	}
	if s.Mode == "" {
		s.Mode = "interactive"
	}
	if s.Harness == "codex" && s.Sandbox == "" {
		s.Sandbox = "workspace-write"
	}
	if s.Harness == "antigravity" && s.Sandbox == "" {
		s.Sandbox = "plan"
	}
	return s
}

var (
	codexEfforts  = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}
	claudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}
)

func allowedValue(name, value string, allowed ...string) error {
	if value != "" && !oneOf(value, allowed...) {
		return fmt.Errorf("unsupported %s %q. Accepted values are %s", name, value, strings.Join(allowed, ", "))
	}
	return nil
}

func (s Settings) validateValues() error {
	for _, field := range []struct{ name, value string }{
		{"account", s.Account},
		{"native_profile", s.NativeProfile},
		{"skill", s.Skill},
		{"workflow", s.Workflow},
	} {
		if field.value != "" && !identifier.MatchString(field.value) {
			if err := s.harnessValueError(field.name, field.value); err != nil {
				return err
			}
			return fmt.Errorf("%s %q must be an identifier (letters, digits, underscores and hyphens, with no leading hyphen)", field.name, field.value)
		}
	}
	if strings.HasPrefix(s.Model, "-") || strings.TrimSpace(s.Model) != s.Model ||
		strings.ContainsFunc(s.Model, unicode.IsControl) {
		if err := s.harnessValueError("model", s.Model); err != nil {
			return err
		}
		return fmt.Errorf("invalid model %q. Use a model name without a leading hyphen, surrounding whitespace or control characters", s.Model)
	}
	for _, field := range []struct {
		name, value string
		allowed     []string
	}{
		{"harness", s.Harness, []string{"codex", "claude", "opencode", "antigravity"}},
		{"mode", s.Mode, []string{"interactive", "exec"}},
		{"speed", s.Speed, []string{"normal", "fast"}},
		{"effort", s.Effort, codexEfforts},
		{"sandbox", s.Sandbox, []string{"workspace-write", "read-only", "default", "acceptEdits", "plan", "dontAsk"}},
		{"placement", s.Placement, []string{"tab", "right", "down"}},
	} {
		if err := allowedValue(field.name, field.value, field.allowed...); err != nil {
			if harnessErr := s.harnessValueError(field.name, field.value); harnessErr != nil {
				return harnessErr
			}
			return err
		}
	}
	if s.Concurrency < 0 {
		return fmt.Errorf("invalid concurrency %d. Use a positive integer", s.Concurrency)
	}
	return nil
}

func (s Settings) harnessValueError(name, value string) error {
	if oneOf(s.Harness, "claude", "opencode", "antigravity") {
		switch name {
		case "account", "native_profile", "speed":
			return fmt.Errorf("%s %q is Codex-only. Omit %s for %s", name, value, name, s.Harness)
		case "mode":
			return allowedValue(s.Harness+" mode", value, "interactive")
		}
	}
	switch s.Harness {
	case "codex":
		if name == "sandbox" {
			return allowedValue("Codex sandbox", value, "workspace-write", "read-only")
		}
	case "claude":
		switch name {
		case "sandbox":
			return allowedValue("Claude sandbox (permission mode)", value, "default", "acceptEdits", "plan", "dontAsk")
		case "effort":
			return allowedValue("Claude effort", value, claudeEfforts...)
		}
	case "opencode":
		if oneOf(name, "effort", "sandbox", "model") {
			return fmt.Errorf("opencode does not support %s %q. Omit %s for opencode", name, value, name)
		}
	case "antigravity":
		switch name {
		case "sandbox":
			return allowedValue("Antigravity sandbox (execution mode)", value, "plan")
		case "effort":
			return fmt.Errorf("Antigravity does not support separate effort %q in Koryphos. Select a model ID with the desired effort from agy models", value)
		}
	}
	return nil
}

func (s Settings) validate() error {
	type field struct{ name, value string }
	fields := []field{{"account", s.Account}, {"native_profile", s.NativeProfile}, {"speed", s.Speed}, {"mode", s.Mode}}
	sandbox, effort := field{"sandbox", s.Sandbox}, field{"effort", s.Effort}
	if s.Harness == "opencode" {
		fields = append(fields, effort, sandbox, field{"model", s.Model})
	} else {
		fields = append(fields, sandbox, effort)
	}
	for _, field := range fields {
		if field.value != "" {
			if err := s.harnessValueError(field.name, field.value); err != nil {
				return err
			}
		}
	}
	if err := s.validateValues(); err != nil {
		return err
	}
	if s.Harness == "antigravity" && s.Model == "" {
		return fmt.Errorf("Antigravity requires an explicit model ID. Select one from agy models")
	}
	return nil
}

func oneOf(value string, allowed ...string) bool {
	for _, option := range allowed {
		if value == option {
			return true
		}
	}
	return false
}

// Executable resolves the absolute launcher path for a harness or local tool.
func Executable(harness string) (string, error) {
	name := harness
	if harness == "antigravity" {
		name = "agy"
	}
	binary, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("locate %s: %w", name, err)
	}
	if !filepath.IsAbs(binary) {
		return "", fmt.Errorf("%s executable must resolve to an absolute path", name)
	}
	return binary, nil
}

// Command returns a complete argument vector without a prompt.
func Command(s Settings, dir, report string, receiver ...string) ([]string, error) {
	s = s.withHarnessDefaults()
	if err := s.validate(); err != nil {
		return nil, err
	}
	dir, err := launchPath("working directory", dir)
	if err != nil {
		return nil, err
	}
	if s.Mode == "exec" {
		report, err = launchPath("report", report)
		if err != nil {
			return nil, err
		}
	}
	var home string
	if s.Account != "" {
		user, err := readUserConfig()
		if err != nil {
			return nil, err
		}
		home, err = user.accountHome(s.Account)
		if err != nil {
			return nil, err
		}
	}
	binary, err := Executable(s.Harness)
	if err != nil {
		return nil, err
	}
	argv := []string{binary}
	if home != "" {
		argv = []string{"/usr/bin/env", "CODEX_HOME=" + home, binary}
	}
	switch s.Harness {
	case "codex":
		argv = s.codexArgs(argv, dir, report, receiver)
	case "claude":
		argv = appendOption(argv, "--model", s.Model)
		argv = appendOption(argv, "--effort", s.Effort)
		argv = appendOption(argv, "--permission-mode", s.Sandbox)
		if len(receiver) > 0 {
			words := make([]string, len(receiver))
			for i, word := range receiver {
				words[i] = "'" + strings.ReplaceAll(word, "'", "'\"'\"'") + "'"
			}
			command, err := json.Marshal(strings.Join(words, " "))
			if err != nil {
				return nil, err
			}
			argv = append(argv, "--settings", fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":%s}]}]}}`, command))
		}
	case "opencode":
		argv = append(argv, dir)
	case "antigravity":
		argv = append(argv, "--no-server", "--model", s.Model, "--mode", s.Sandbox,
			"--settings", `{"agentViewOnStart":false,"toolPermission":"request-review","artifactReviewPolicy":"asks-for-review"}`)
	}
	return argv, nil
}

func (s Settings) codexArgs(argv []string, dir, report string, receiver []string) []string {
	if s.Mode == "exec" {
		argv = append(argv, "exec", "-o", report, "--no-subagents")
	}
	argv = append(argv, "-C", dir)
	if s.Sandbox == "workspace-write" {
		argv = append(argv, "--approve-for-me")
	} else {
		argv = append(argv, "--sandbox", s.Sandbox)
	}
	argv = appendOption(argv, "-m", s.Model)
	argv = appendOption(argv, "-p", s.NativeProfile)
	if s.Effort != "" {
		argv = append(argv, "-c", "model_reasoning_effort="+s.Effort)
	}
	switch s.Speed {
	case "normal":
		argv = append(argv, "-c", "service_tier=default")
	case "fast":
		argv = append(argv, "-c", "service_tier=fast")
	}
	if len(receiver) > 0 {
		// JSON string escapes are TOML basic string escapes. TOML also requires DEL to be escaped.
		value, _ := json.Marshal(receiver)
		argv = append(argv, "-c", "notify="+strings.ReplaceAll(string(value), "\x7f", `\u007f`))
	}
	if s.Mode == "exec" {
		argv = append(argv, "--")
	}
	return argv
}

func appendOption(argv []string, option, value string) []string {
	if value == "" {
		return argv
	}
	return append(argv, option, value)
}

func absolutePath(path string) bool {
	return filepath.IsAbs(path) && !strings.ContainsFunc(path, unicode.IsControl)
}

func launchPath(name, path string) (string, error) {
	if path == "" || strings.ContainsFunc(path, unicode.IsControl) {
		return "", fmt.Errorf("invalid %s path", name)
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve %s path: %w", name, err)
	}
	return pathUnder(cwd, path), nil
}

// Keep parent components so filesystem resolution can follow symlinks first.
func pathUnder(dir, path string) string {
	const separator = string(os.PathSeparator)
	return strings.TrimSuffix(dir, separator) + separator + path
}
