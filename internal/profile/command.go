package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// EffortPolicy describes the effort levels and bounds Koryphos can enforce.
type EffortPolicy struct {
	Enforced      bool     `json:"enforced"`
	OrderedLevels []string `json:"ordered_levels,omitempty"`
	MinimumEffort string   `json:"minimum_effort,omitempty"`
	MaximumEffort string   `json:"maximum_effort,omitempty"`
}

func (s Settings) orderedEfforts() []string {
	switch s.withHarnessDefaults().Harness {
	case "codex":
		return codexEfforts
	case "claude":
		return claudeEfforts
	default:
		return nil
	}
}

func (s Settings) EffortPolicy() EffortPolicy {
	levels := s.orderedEfforts()
	if levels == nil {
		return EffortPolicy{}
	}
	return EffortPolicy{Enforced: true, OrderedLevels: slices.Clone(levels), MinimumEffort: s.MinimumEffort, MaximumEffort: s.MaximumEffort}
}

// ErrEffortBounds identifies a configuration that cannot meet the effort bounds.
var ErrEffortBounds = errors.New("invalid effort bounds")

// ErrEffortInherited identifies configured effort bounds with an omitted (inherited) effort.
var ErrEffortInherited = fmt.Errorf("%w: inherited harness effort cannot satisfy configured effort bounds. Set an explicit effort within the permitted range", ErrEffortBounds)

func (s Settings) validateEffortBounds() error {
	if s.MinimumEffort == "" && s.MaximumEffort == "" {
		return nil
	}
	for _, field := range []struct{ name, value string }{
		{"minimum_effort", s.MinimumEffort},
		{"maximum_effort", s.MaximumEffort},
		{"effort", s.Effort},
	} {
		if field.value != "" {
			if err := s.harnessValueError(field.name, field.value); err != nil {
				return err
			}
		}
	}
	levels := s.orderedEfforts()
	minimum, maximum, effort := slices.Index(levels, s.MinimumEffort), slices.Index(levels, s.MaximumEffort), slices.Index(levels, s.Effort)
	switch {
	case minimum >= 0 && maximum >= 0 && minimum > maximum:
		return fmt.Errorf("minimum_effort %q exceeds maximum_effort %q", s.MinimumEffort, s.MaximumEffort)
	case effort >= 0 && minimum >= 0 && effort < minimum:
		return fmt.Errorf("effort %q is below minimum_effort %q", s.Effort, s.MinimumEffort)
	case effort >= 0 && maximum >= 0 && effort > maximum:
		return fmt.Errorf("effort %q is above maximum_effort %q", s.Effort, s.MaximumEffort)
	}
	return nil
}

func (s Settings) requireExplicitEffort() error {
	if (s.MinimumEffort != "" || s.MaximumEffort != "") && s.Effort == "" {
		return ErrEffortInherited
	}
	return nil
}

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
		{"harness", s.Harness, []string{"codex", "claude", "opencode", "opencode-native", "antigravity"}},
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
	if err := s.validateEffortBounds(); err != nil {
		return fmt.Errorf("%w: %w", ErrEffortBounds, err)
	}
	if s.Guidance != "" {
		switch {
		case strings.TrimSpace(s.Guidance) == "":
			return fmt.Errorf("guidance must be nonempty after trimming whitespace")
		case len(s.Guidance) > 4096:
			return fmt.Errorf("guidance must be at most 4096 bytes")
		case strings.ContainsFunc(s.Guidance, func(r rune) bool {
			return r != '\n' && r != '\r' && r != '\t' && unicode.IsControl(r)
		}):
			return fmt.Errorf("guidance contains a disallowed control character")
		}
	}
	return nil
}

func (s Settings) harnessValueError(name, value string) error {
	if oneOf(name, "minimum_effort", "maximum_effort") {
		switch s.withHarnessDefaults().Harness {
		case "codex":
			return allowedValue("Codex "+name, value, codexEfforts...)
		case "claude":
			return allowedValue("Claude "+name, value, claudeEfforts...)
		case "opencode", "opencode-native":
			return fmt.Errorf("%s does not support %s because model variants have no CLI-enforced effort hierarchy. Use guidance for advisory effort preferences", s.Harness, name)
		case "antigravity":
			return fmt.Errorf("Antigravity does not support %s. Select a model ID with the desired effort from agy models and use guidance for advisory effort preferences", name)
		}
	}
	if oneOf(s.Harness, "claude", "opencode", "opencode-native", "antigravity") {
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
	case "opencode", "opencode-native":
		if name == "sandbox" {
			return allowedValue(s.Harness+" sandbox", value, "workspace-write", "read-only", "default")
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
	if oneOf(s.Harness, "opencode", "opencode-native") {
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
	if err := s.requireExplicitEffort(); err != nil {
		return err
	}
	if s.Harness == "antigravity" && s.Model == "" {
		return fmt.Errorf("Antigravity requires an explicit model ID. Select one from agy models")
	}
	if oneOf(s.Harness, "opencode", "opencode-native") {
		if _, _, err := s.opencodeModelRef(); err != nil {
			return err
		}
	}
	return nil
}

func modelVariant(model string) string {
	_, variant, _ := strings.Cut(model, "#")
	return variant
}

// opencodeModelRef splits an OpenCode model reference into its provider/model
// base and the full reference including any #variant. Effort and an embedded
// variant must agree; effort without a model cannot be expressed.
func (s Settings) opencodeModelRef() (base, ref string, err error) {
	if s.Effort != "" && s.Model == "" {
		return "", "", fmt.Errorf("effort %q requires model for %s. Set model to a provider/model reference or omit effort", s.Effort, s.Harness)
	}
	if s.Model == "" {
		return "", "", nil
	}
	base, variant, hasVariant := strings.Cut(s.Model, "#")
	provider, id, hasSlash := strings.Cut(base, "/")
	if !hasSlash || provider == "" || id == "" || strings.Contains(id, "/") {
		return "", "", fmt.Errorf("invalid model %q for %s. Use a provider/model reference, optionally with a #variant suffix", s.Model, s.Harness)
	}
	if hasVariant {
		if variant == "" || strings.ContainsFunc(variant, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_'
		}) {
			return "", "", fmt.Errorf("invalid model variant in %q for %s. Use letters, digits, hyphens or underscores after #", s.Model, s.Harness)
		}
		if s.Effort != "" && s.Effort != variant {
			return "", "", fmt.Errorf("model variant %q in %q does not match effort %q for %s. Set only one of them", variant, s.Model, s.Effort, s.Harness)
		}
	}
	ref = base
	if s.Effort != "" {
		ref = base + "#" + s.Effort
	} else if hasVariant {
		ref = s.Model
	}
	return base, ref, nil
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
	return command(s, dir, "", report, receiver)
}

// WorkerCommand requires the launcher to set the pinned working directory.
// Harnesses resolve "." from that directory because macOS volume aliases
// cannot be resolved component by component. Profile state uses the checkout path.
func WorkerCommand(s Settings, dir string, receiver ...string) ([]string, error) {
	return WorkerCommandWithSession(s, dir, "", receiver...)
}

// SupportsSessionResume reports whether the harness can resume an exact native ID.
func SupportsSessionResume(harness string) bool {
	return harness == "codex" || harness == "claude"
}

func ValidSessionID(id string) bool {
	return id != "" && !strings.HasPrefix(id, "-") && !strings.ContainsFunc(id, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func WorkerCommandWithSession(s Settings, dir, sessionID string, receiver ...string) ([]string, error) {
	s = s.withHarnessDefaults()
	if err := validateResume(s, sessionID); err != nil {
		return nil, err
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	return commandWithBinding(s, dir, ".", "", receiver, "", "", sessionID)
}

func validateResume(s Settings, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	switch {
	case !SupportsSessionResume(s.Harness):
		return fmt.Errorf("harness_unsupported: exact session resume is unavailable")
	case !ValidSessionID(sessionID):
		return fmt.Errorf("session_missing: invalid native session ID")
	case s.Mode == "exec":
		return fmt.Errorf("settings_changed: session resume requires interactive mode")
	}
	return nil
}

func command(s Settings, dir, cwd, report string, receiver []string) ([]string, error) {
	s = s.withHarnessDefaults()
	if err := s.validate(); err != nil {
		return nil, err
	}
	return commandWithBinding(s, dir, cwd, report, receiver, "", "")
}

func commandWithBinding(s Settings, dir, cwd, report string, receiver []string, binary, home string, session ...string) ([]string, error) {
	var sessionID string
	if len(session) > 0 {
		sessionID = session[0]
	}
	dir, err := launchPath("working directory", dir)
	if err != nil {
		return nil, err
	}
	if cwd == "" {
		cwd = dir
	}
	if s.Mode == "exec" {
		report, err = launchPath("report", report)
		if err != nil {
			return nil, err
		}
	}
	if binary == "" {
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
		binary, err = Executable(s.Harness)
		if err != nil {
			return nil, err
		}
	}
	argv := []string{binary}
	if home != "" {
		argv = []string{"/usr/bin/env", "CODEX_HOME=" + home, binary}
	}
	switch s.Harness {
	case "codex":
		if sessionID != "" {
			argv = append(argv, "resume")
		}
		argv = s.codexArgs(argv, cwd, report, receiver)
		if sessionID != "" {
			argv = append(argv, sessionID)
		}
	case "claude":
		argv = appendOption(argv, "--resume", sessionID)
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
	case "opencode", "opencode-native":
		argv, err = s.opencodeArgs(argv, dir, cwd)
		if err != nil {
			return nil, err
		}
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

type opencodePermission struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

func opencodeSandboxRules(sandbox string) []opencodePermission {
	allow := []string{"read", "glob", "grep", "webfetch", "websearch"}
	if sandbox == "workspace-write" {
		allow = append(allow, "edit", "shell", "skill", "subagent")
	}
	rules := []opencodePermission{{Action: "*", Resource: "*", Effect: "deny"}}
	for _, action := range allow {
		rules = append(rules, opencodePermission{Action: action, Resource: "*", Effect: "allow"})
	}
	if sandbox == "workspace-write" {
		rules = append(rules, opencodePermission{Action: "external_directory", Resource: "*", Effect: "deny"})
	}
	return rules
}

// opencodeArgs builds the launch for the OpenCode family. Without managed
// settings the legacy launch is preserved. Managed settings need a private
// server (--standalone): the shared background service ignores
// OPENCODE_CONFIG_CONTENT, so only a standalone process loads the per-worker
// agent, its model/variant, and its permission rules.
func (s Settings) opencodeArgs(argv []string, dir, cwd string) ([]string, error) {
	managedSandbox := oneOf(s.Sandbox, "read-only", "workspace-write")
	if s.Model == "" && s.Effort == "" && !managedSandbox {
		return append(argv, cwd), nil
	}
	base, ref, err := s.opencodeModelRef()
	if err != nil {
		return nil, err
	}
	type agent struct {
		Description string               `json:"description"`
		Mode        string               `json:"mode"`
		Model       string               `json:"model,omitempty"`
		Permissions []opencodePermission `json:"permissions,omitempty"`
	}
	type ocConfig struct {
		Model        string               `json:"model,omitempty"`
		DefaultAgent string               `json:"default_agent"`
		Agents       map[string]agent     `json:"agents"`
		Permissions  []opencodePermission `json:"permissions,omitempty"`
	}
	var rules []opencodePermission
	if managedSandbox {
		rules = opencodeSandboxRules(s.Sandbox)
	}
	stateHome, err := s.opencodeStateHome(dir)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(ocConfig{
		Model:        base,
		DefaultAgent: "koryphos-worker",
		Agents: map[string]agent{"koryphos-worker": {
			Description: "Koryphos worker with the profile's model, effort and sandbox from config, not from instructions",
			Mode:        "primary",
			Model:       ref,
			Permissions: rules,
		}},
		Permissions: rules,
	})
	if err != nil {
		return nil, err
	}
	return []string{"/usr/bin/env", "OPENCODE_CONFIG_CONTENT=" + string(data), "XDG_STATE_HOME=" + stateHome, argv[0], "--standalone", cwd}, nil
}

// opencodeStateHome returns a per-worker OpenCode state directory. The TUI
// session variant otherwise comes from the user's stored variant preference
// for the model, silently overriding the agent's requested variant; a fresh
// state home makes the agent configuration authoritative and keeps workers
// from overwriting each other's UI state. Credentials live in the data home
// and are unaffected.
func (s Settings) opencodeStateHome(dir string) (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate state home for %s: %w", s.Harness, err)
		}
		base = filepath.Join(home, ".local", "state")
	} else if !filepath.IsAbs(base) {
		return "", fmt.Errorf("XDG_STATE_HOME must be absolute")
	}
	key := strings.Join([]string{dir, s.Harness, s.Model, s.Effort, s.Sandbox}, "\x00")
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(base, "koryphos", "opencode", hex.EncodeToString(sum[:8])), nil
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
