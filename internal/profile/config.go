// Package profile resolves Koryphos worker settings and builds harness arguments.
package profile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
)

// Settings holds the options for a worker. Empty strings and zero concurrency
// in overrides inherit values from the lower-priority layers.
type Settings struct {
	Category      string `json:"category,omitempty" toml:"-"`
	Profile       string `json:"profile,omitempty" toml:"-"`
	Harness       string `json:"harness" toml:"harness"`
	Model         string `json:"model" toml:"model"`
	Effort        string `json:"effort" toml:"effort"`
	Speed         string `json:"speed" toml:"speed"`
	Account       string `json:"account" toml:"account"`
	Sandbox       string `json:"sandbox" toml:"sandbox"`
	Skill         string `json:"skill" toml:"skill"`
	Workflow      string `json:"workflow" toml:"workflow"`
	Mode          string `json:"mode" toml:"mode"`
	Placement     string `json:"placement" toml:"placement"`
	NativeProfile string `json:"native_profile" toml:"native_profile"`
	Concurrency   int    `json:"concurrency" toml:"concurrency"`
	MinimumEffort string `json:"minimum_effort,omitempty" toml:"minimum_effort"`
	MaximumEffort string `json:"maximum_effort,omitempty" toml:"maximum_effort"`
	Guidance      string `json:"guidance,omitempty" toml:"guidance"`

	GuidanceApplicabilityUncertain bool `json:"guidance_applicability_uncertain,omitempty" toml:"-"`
}

// Example is a user configuration using the built-in profile name.
const Example = `concurrency = 4
placement = "tab"

[profiles.default]
harness = "codex"
mode = "interactive"
sandbox = "workspace-write"

# Accounts and their absolute CODEX_HOME paths belong in the user config.
# [accounts]
# team = "/absolute/path/to/codex-home"
`

type config struct {
	Concurrency    int                 `toml:"concurrency"`
	Placement      string              `toml:"placement"`
	Profiles       map[string]Settings `toml:"profiles"`
	Accounts       map[string]string   `toml:"accounts"`
	CategoryValues map[string]any      `toml:"categories"`
	RoutingValues  map[string]any      `toml:"routing"`
	categories     map[string][]string
	policies       map[string]policyPatch
}

const (
	defaultName        = "default"
	defaultConcurrency = 4
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)
var categories = []string{"exploration", "mechanical", "implementation", "review", "research", "documentation"}

// Resolve overlays the named profile from each file and then applies invocation
// and worker settings, in increasing order of priority.
func Resolve(root, name string, invocation, worker Settings) (Settings, error) {
	return ResolveWorker(root, &name, "", invocation, worker)
}

// ResolveWorker uses the user category mapping when no profile was explicitly
// selected. Category and profile metadata are recorded only for category starts.
func ResolveWorker(root string, explicitProfile *string, category string, invocation, worker Settings) (Settings, error) {
	route, err := buildRoute(root, RouteRequest{Profile: explicitProfile, Category: category, Invocation: invocation, Worker: worker})
	if err != nil {
		return Settings{}, err
	}
	return route.Candidates[0].Settings, nil
}

// DefaultConcurrency resolves the run limit while still rejecting merged
// default-profile conflicts; only an omitted effort under configured bounds
// is deferred to worker launch.
func DefaultConcurrency(root string) (int, error) {
	user, project, err := readConfigs(root)
	if err != nil {
		return 0, err
	}
	s, err := resolveSettings(defaultName, user, project, Settings{}, Settings{}, nil)
	if err != nil && !errors.Is(err, ErrEffortInherited) {
		return 0, err
	}
	if _, err := user.accountHome(s.Account); err != nil {
		return 0, err
	}
	return s.Concurrency, nil
}

// ValidateCurrentEffortBounds checks the worker's launch effort against current user policy.
func ValidateCurrentEffortBounds(name string, recorded Settings) error {
	user, err := readUserConfig()
	if err != nil {
		return err
	}
	checkProfile := func(profileName string, current Settings) error {
		if current.MinimumEffort == "" && current.MaximumEffort == "" {
			return nil
		}
		candidate := recorded.withHarnessDefaults()
		candidate.MinimumEffort, candidate.MaximumEffort = current.MinimumEffort, current.MaximumEffort
		err := candidate.validateEffortBounds()
		if err == nil && len(candidate.orderedEfforts()) == 0 {
			err = fmt.Errorf("harness %q does not support ordered effort bounds", candidate.Harness)
		}
		if err != nil {
			return fmt.Errorf("profile %q: %w: %w", profileName, ErrEffortBounds, err)
		}
		return candidate.requireExplicitEffort()
	}
	if name != "" {
		return checkProfile(name, user.Profiles[name])
	}
	// Historical ledgers without recorded profile provenance cannot be checked
	// against default alone if any named user profile enforces effort bounds.
	for _, profileName := range profileNames(user) {
		if err := checkProfile(profileName, user.Profiles[profileName]); err != nil {
			return fmt.Errorf("legacy worker has no recorded profile name and cannot be verified against %w; retire it and start a replacement worker", err)
		}
	}
	return nil
}

func resolve(name string, user, project config, invocation, worker Settings) (Settings, error) {
	s, err := resolveSettings(name, user, project, invocation, worker, nil)
	if err != nil {
		return Settings{}, err
	}
	_, err = user.accountHome(s.Account)
	return s, err
}

func resolveSettings(name string, user, project config, invocation, worker Settings, sources map[string]string) (Settings, error) {
	if name == "" {
		name = defaultName
	}
	userSettings, inUser := user.Profiles[name]
	projectSettings, inProject := project.Profiles[name]
	if name != defaultName && !inUser && !inProject {
		return Settings{}, fmt.Errorf("unknown profile %q. Accepted names are %s", name, strings.Join(profileNames(user, project), ", "))
	}
	var s Settings
	for _, layer := range []struct {
		scope    string
		settings Settings
	}{
		{"built_in", Settings{Placement: "tab", Concurrency: defaultConcurrency}},
		{"user", Settings{Concurrency: user.Concurrency, Placement: user.Placement}},
		{"user_profile", userSettings},
		{"project", Settings{Concurrency: project.Concurrency, Placement: project.Placement}},
		{"project_profile", projectSettings},
		{"invocation", invocation},
		{"worker", worker},
	} {
		s.overlay(layer.settings, layer.scope, sources)
	}
	defaults := s.withHarnessDefaults()
	for _, name := range []string{"harness", "mode", "sandbox"} {
		var before, after string
		switch name {
		case "harness":
			before, after = s.Harness, defaults.Harness
		case "mode":
			before, after = s.Mode, defaults.Mode
		case "sandbox":
			before, after = s.Sandbox, defaults.Sandbox
		}
		if sources != nil && before != after {
			sources[name] = "harness_default"
		}
	}
	s = defaults
	if userSettings.Guidance != "" {
		// A configured model belongs to its profile's harness, including the default harness.
		guidanceHarness := userSettings.Harness
		if userSettings.Model != "" {
			guidanceHarness = userSettings.withHarnessDefaults().Harness
		}
		s.GuidanceApplicabilityUncertain = (guidanceHarness != "" && guidanceHarness != s.Harness) ||
			(userSettings.Model != "" && userSettings.Model != s.Model)
	}
	if oneOf(userSettings.Sandbox, "read-only", "plan") &&
		projectSettings.Sandbox != "" && projectSettings.Sandbox != userSettings.Sandbox {
		return s, fmt.Errorf("project profile %q sandbox %q weakens the user sandbox setting. Use %q or omit sandbox", name, projectSettings.Sandbox, userSettings.Sandbox)
	}
	if err := s.validate(); err != nil {
		if projectSettings.Sandbox != "" && invocation.Sandbox == "" && worker.Sandbox == "" {
			if sandboxErr := s.projectSandboxError(); sandboxErr != nil {
				err = sandboxErr
			}
		}
		return s, fmt.Errorf("profile %q: %w", name, err)
	}
	return s, nil
}

// List returns the sorted union of configured names and the built-in default.
func List(root string) ([]string, error) {
	user, project, err := readConfigs(root)
	if err != nil {
		return nil, err
	}
	return profileNames(user, project), nil
}

// ProfileSummary describes effective settings and any remaining launch requirements.
type ProfileSummary struct {
	Profile          string            `json:"profile"`
	Settings         Settings          `json:"settings"`
	Sources          map[string]string `json:"sources"`
	Inherited        []string          `json:"inherited"`
	EffortPolicy     EffortPolicy      `json:"effort_policy"`
	GuidanceAdvisory bool              `json:"guidance_advisory,omitempty"`
	ValidationError  string            `json:"validation_error,omitempty"`
}

// InspectAll resolves every profile without probing harnesses or account homes.
func InspectAll(root string) ([]ProfileSummary, error) {
	user, project, err := readConfigs(root)
	if err != nil {
		return nil, err
	}
	names := profileNames(user, project)
	summaries := make([]ProfileSummary, 0, len(names))
	for _, name := range names {
		sources := map[string]string{}
		s, err := resolveSettings(name, user, project, Settings{}, Settings{}, sources)
		summary := ProfileSummary{
			Profile: name, Settings: s, Sources: sources, Inherited: s.Inherited(),
			EffortPolicy: s.EffortPolicy(), GuidanceAdvisory: s.Guidance != "",
		}
		if err != nil {
			summary.ValidationError = err.Error()
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

func profileNames(configs ...config) []string {
	names := map[string]struct{}{defaultName: {}}
	for _, cfg := range configs {
		for name := range cfg.Profiles {
			names[name] = struct{}{}
		}
	}
	list := make([]string, 0, len(names))
	for name := range names {
		list = append(list, name)
	}
	sort.Strings(list)
	return list
}

func (s *Settings) overlay(v Settings, scope string, sources map[string]string) {
	for _, field := range []struct {
		name string
		dst  *string
		src  string
	}{
		{"harness", &s.Harness, v.Harness}, {"model", &s.Model, v.Model}, {"effort", &s.Effort, v.Effort},
		{"speed", &s.Speed, v.Speed}, {"account", &s.Account, v.Account}, {"sandbox", &s.Sandbox, v.Sandbox},
		{"skill", &s.Skill, v.Skill}, {"workflow", &s.Workflow, v.Workflow}, {"mode", &s.Mode, v.Mode},
		{"placement", &s.Placement, v.Placement}, {"native_profile", &s.NativeProfile, v.NativeProfile},
		{"minimum_effort", &s.MinimumEffort, v.MinimumEffort}, {"maximum_effort", &s.MaximumEffort, v.MaximumEffort},
		{"guidance", &s.Guidance, v.Guidance},
	} {
		if field.src != "" {
			*field.dst = field.src
			if sources != nil {
				sources[field.name] = scope
			}
		}
	}
	if v.Concurrency != 0 {
		s.Concurrency = v.Concurrency
		if sources != nil {
			sources["concurrency"] = scope
		}
	}
}

func readConfigs(root string) (config, config, error) {
	user, err := readUserConfig()
	if err != nil || root == "" {
		return user, config{}, err
	}
	project, err := readConfig(pathUnder(root, ".koryphos.toml"), true)
	return user, project, err
}

func readUserConfig() (config, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return config{}, err
		}
		dir = pathUnder(home, ".config")
	}
	if !filepath.IsAbs(dir) {
		return config{}, fmt.Errorf("XDG_CONFIG_HOME must be absolute")
	}
	return readConfig(pathUnder(dir, "koryphos/config.toml"), false)
}

// AccountHomes returns configured account paths and their resolvable canonical forms.
func AccountHomes() ([]string, error) {
	user, err := readUserConfig()
	if err != nil {
		return nil, err
	}
	return user.accountHomes(), nil
}

func (cfg config) accountHomes() []string {
	homes := make(map[string]bool)
	for _, path := range cfg.Accounts {
		homes[path] = true
		if canonical, err := filepath.EvalSymlinks(path); err == nil {
			homes[canonical] = true
		}
	}
	paths := make([]string, 0, len(homes))
	for path := range homes {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	slices.SortStableFunc(paths, func(a, b string) int { return len(b) - len(a) })
	return paths
}

func readConfig(path string, project bool) (config, error) {
	const maxConfigSize = 1 << 20
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return config{}, nil
	}
	if err != nil {
		return config{}, err
	}
	if !info.Mode().IsRegular() {
		return config{}, fmt.Errorf("%s: config must be a regular file", path)
	}

	// A replacement FIFO must not block open between Stat and OpenFile.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return config{}, nil
	}
	if err != nil {
		return config{}, err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return config{}, err
	}
	if !info.Mode().IsRegular() {
		return config{}, fmt.Errorf("%s: config must be a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxConfigSize+1))
	if err != nil {
		return config{}, err
	}
	if len(data) > maxConfigSize {
		return config{}, fmt.Errorf("%s: config exceeds %d bytes", path, maxConfigSize)
	}
	var cfg config
	meta, err := toml.Decode(string(data), &cfg)
	if err != nil {
		// Parser diagnostics can quote input, including private config values.
		if syntaxErr, ok := err.(toml.ParseError); ok {
			return config{}, fmt.Errorf("%s: invalid TOML at line %d, column %d", path, syntaxErr.Position.Line, syntaxErr.Position.Col)
		}
		// The decoder may reject the type before validateKeys can run.
		for _, key := range meta.Keys() {
			if len(key) == 3 && key[0] == "profiles" {
				if keyErr := profilePolicyKeyError(key[2], meta.Type(key...), project); keyErr != nil {
					return config{}, fmt.Errorf("%s: profile %q: %w", path, key[1], keyErr)
				}
			}
		}
		return config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.validateKeys(meta, project); err != nil {
		return config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.parseRouting(); err != nil {
		return config{}, fmt.Errorf("%s: %w", path, err)
	}
	for _, name := range profileNames(cfg) {
		s := cfg.Profiles[name]
		if _, err := cfg.accountHome(s.Account); err != nil {
			if harnessErr := s.harnessValueError("account", s.Account); harnessErr != nil {
				err = harnessErr
			}
			return config{}, fmt.Errorf("profile %q: %w", name, err)
		}
	}
	return cfg, nil
}

var projectSandboxes = []string{"workspace-write", "read-only", "default", "plan"}

func (s Settings) projectSandboxError() error {
	allowed := slices.Clone(projectSandboxes)
	allowed = slices.DeleteFunc(allowed, func(value string) bool {
		return s.harnessValueError("sandbox", value) != nil
	})
	if len(allowed) == 0 {
		return s.harnessValueError("sandbox", s.Sandbox)
	}
	return allowedValue("project sandbox", s.Sandbox, allowed...)
}

func (cfg config) validateKeys(meta toml.MetaData, project bool) error {
	for _, key := range meta.Undecoded() {
		// Categories and nested routing tables are decoded into dynamic values.
		// parseRouting validates every key in those tables.
		if key[0] == "routing" || key[0] == "categories" {
			continue
		}
		return unknownSetting(key.String(), len(key) >= 3 && key[0] == "profiles", project)
	}
	for _, key := range meta.Keys() {
		switch {
		case len(key) == 1 && key[0] == "concurrency":
			if cfg.Concurrency < 1 {
				return fmt.Errorf("invalid concurrency %d. Use a positive integer", cfg.Concurrency)
			}
		case len(key) == 1 && key[0] == "placement":
			if cfg.Placement == "" {
				return emptySetting("placement")
			}
			if err := allowedValue("placement", cfg.Placement, "tab", "right", "down"); err != nil {
				return err
			}
		case key[0] == "accounts":
			if project {
				return fmt.Errorf("accounts are user-only")
			}
			if len(key) == 2 && (!identifier.MatchString(key[1]) || !absolutePath(cfg.Accounts[key[1]])) {
				return fmt.Errorf("account %q requires an identifier and an absolute CODEX_HOME", key[1])
			}
		case key[0] == "categories" || key[0] == "routing":
			if project {
				if key[0] == "routing" {
					return fmt.Errorf("routing is user-only")
				}
				return fmt.Errorf("categories are user-only")
			}
		case key[0] == "profiles":
			if len(key) >= 2 && !identifier.MatchString(key[1]) {
				return fmt.Errorf("invalid profile name %q. Use ASCII letters, digits, underscores and hyphens, with no leading hyphen", key[1])
			}
			if len(key) == 3 {
				s := cfg.Profiles[key[1]]
				if err := s.validateKey(key[2], meta.Type(key...), project); err != nil {
					return fmt.Errorf("profile %q: %w", key[1], err)
				}
				if project {
					switch key[2] {
					case "account", "native_profile":
						value := s.Account
						if key[2] == "native_profile" {
							value = s.NativeProfile
						}
						return fmt.Errorf("%s %q is Codex-only and belongs in user config. Omit it from project config", key[2], value)
					case "sandbox":
						if !oneOf(s.Sandbox, projectSandboxes...) {
							return fmt.Errorf("profile %q: %w", key[1], s.projectSandboxError())
						}
					}
				}
			}
		default:
			return unknownSetting(key.String(), false, project)
		}
	}
	// Check profile values independently of inheritance so a higher layer cannot
	// hide malformed or unknown values in a file.
	for _, name := range profileNames(cfg) {
		s := cfg.Profiles[name]
		if err := s.validateValues(); err != nil {
			return fmt.Errorf("profile %q: %w", name, err)
		}
	}
	return nil
}

func unknownSetting(key string, inProfile, project bool) error {
	accepted := "concurrency, placement, profiles"
	if inProfile {
		accepted = "harness, model, effort, speed, sandbox, skill, workflow, mode, placement, concurrency"
		if !project {
			accepted += ", account, native_profile, minimum_effort, maximum_effort, guidance"
		}
	} else if !project {
		accepted += ", accounts, categories"
	}
	return fmt.Errorf("unknown setting %s. Accepted keys are %s", key, accepted)
}

func (s Settings) validateKey(key, kind string, project bool) error {
	if err := profilePolicyKeyError(key, kind, project); err != nil {
		return err
	}
	var value string
	switch key {
	case "harness":
		value = s.Harness
	case "model":
		value = s.Model
	case "effort":
		value = s.Effort
	case "minimum_effort":
		value = s.MinimumEffort
	case "maximum_effort":
		value = s.MaximumEffort
	case "guidance":
		value = s.Guidance
	case "speed":
		value = s.Speed
	case "account":
		value = s.Account
	case "sandbox":
		value = s.Sandbox
	case "skill":
		value = s.Skill
	case "workflow":
		value = s.Workflow
	case "mode":
		value = s.Mode
	case "placement":
		value = s.Placement
	case "native_profile":
		value = s.NativeProfile
	case "concurrency":
		if kind != "Integer" || s.Concurrency < 1 {
			return fmt.Errorf("invalid concurrency %d. Use a positive integer", s.Concurrency)
		}
		return nil
	default:
		return unknownSetting(key, true, project)
	}
	if kind != "String" {
		return fmt.Errorf("%s must be a nonempty string", key)
	}
	if value == "" {
		if err := s.harnessValueError(key, value); err != nil {
			return err
		}
		return emptySetting(key)
	}
	return nil
}

func profilePolicyKeyError(key, kind string, project bool) error {
	if oneOf(key, "minimum_effort", "maximum_effort", "guidance") {
		if project {
			return fmt.Errorf("%s belongs in user config. Omit it from project config", key)
		}
		if kind != "String" {
			return fmt.Errorf("%s must be a nonempty string", key)
		}
	}
	return nil
}

func emptySetting(name string) error {
	if name == "speed" {
		return fmt.Errorf("speed %q is empty. Remove the key to inherit, or use %q for the normal tier", "", "normal")
	}
	return fmt.Errorf("%s %q is empty. Remove the key to inherit", name, "")
}

func (cfg config) accountHome(alias string) (string, error) {
	if alias == "" {
		return "", nil
	}
	path, ok := cfg.Accounts[alias]
	if !ok {
		aliases := make([]string, 0, len(cfg.Accounts))
		for name := range cfg.Accounts {
			aliases = append(aliases, name)
		}
		sort.Strings(aliases)
		accepted := strings.Join(aliases, ", ")
		if accepted == "" {
			accepted = "none configured"
		}
		return "", fmt.Errorf("unknown account alias %q. Accepted aliases are %s", alias, accepted)
	}
	return path, nil
}
