// Package profile resolves Koryphos worker settings and builds harness arguments.
package profile

import (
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
	Concurrency int                 `toml:"concurrency"`
	Placement   string              `toml:"placement"`
	Profiles    map[string]Settings `toml:"profiles"`
	Accounts    map[string]string   `toml:"accounts"`
	Categories  map[string]string   `toml:"categories"`
}

const defaultName = "default"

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
	if err := allowedValue("category", category, categories...); err != nil {
		return Settings{}, err
	}
	user, project, err := readConfigs(root)
	if err != nil {
		return Settings{}, err
	}
	name := user.Categories[category]
	if explicitProfile != nil {
		name = *explicitProfile
	}
	if name == "" {
		name = defaultName
	}
	settings, err := resolve(name, user, project, invocation, worker)
	if err != nil {
		return Settings{}, err
	}
	if category != "" {
		settings.Category = category
		settings.Profile = name
	}
	return settings, nil
}

func resolve(name string, user, project config, invocation, worker Settings) (Settings, error) {
	if name == "" {
		name = defaultName
	}
	userSettings, inUser := user.Profiles[name]
	projectSettings, inProject := project.Profiles[name]
	if name != defaultName && !inUser && !inProject {
		return Settings{}, fmt.Errorf("unknown profile %q. Accepted names are %s", name, strings.Join(profileNames(user, project), ", "))
	}
	if oneOf(userSettings.Sandbox, "read-only", "plan") &&
		projectSettings.Sandbox != "" && projectSettings.Sandbox != userSettings.Sandbox {
		return Settings{}, fmt.Errorf("project profile %q sandbox %q weakens the user sandbox setting. Use %q or omit sandbox", name, projectSettings.Sandbox, userSettings.Sandbox)
	}
	s := Settings{Placement: "tab", Concurrency: 4}
	for _, layer := range []Settings{
		{Concurrency: user.Concurrency, Placement: user.Placement},
		userSettings,
		{Concurrency: project.Concurrency, Placement: project.Placement},
		projectSettings,
		invocation,
		worker,
	} {
		s.overlay(layer)
	}
	s = s.withHarnessDefaults()
	if err := s.validate(); err != nil {
		if projectSettings.Sandbox != "" && invocation.Sandbox == "" && worker.Sandbox == "" {
			if sandboxErr := s.projectSandboxError(); sandboxErr != nil {
				err = sandboxErr
			}
		}
		return Settings{}, fmt.Errorf("profile %q: %w", name, err)
	}
	if _, err := user.accountHome(s.Account); err != nil {
		return Settings{}, err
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

func (s *Settings) overlay(v Settings) {
	for _, field := range []struct {
		dst *string
		src string
	}{
		{&s.Harness, v.Harness}, {&s.Model, v.Model}, {&s.Effort, v.Effort},
		{&s.Speed, v.Speed}, {&s.Account, v.Account}, {&s.Sandbox, v.Sandbox},
		{&s.Skill, v.Skill}, {&s.Workflow, v.Workflow}, {&s.Mode, v.Mode},
		{&s.Placement, v.Placement}, {&s.NativeProfile, v.NativeProfile},
	} {
		if field.src != "" {
			*field.dst = field.src
		}
	}
	if v.Concurrency != 0 {
		s.Concurrency = v.Concurrency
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
		return config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.validateKeys(meta, project); err != nil {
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
	if keys := meta.Undecoded(); len(keys) != 0 {
		key := keys[0]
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
		case key[0] == "categories":
			if project {
				return fmt.Errorf("categories are user-only")
			}
			if len(key) == 2 {
				if key[1] == "" {
					return fmt.Errorf("category name must be nonempty")
				}
				if err := allowedValue("category", key[1], categories...); err != nil {
					return err
				}
				if !identifier.MatchString(cfg.Categories[key[1]]) {
					return fmt.Errorf("category %q requires a profile name", key[1])
				}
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
			accepted += ", account, native_profile"
		}
	} else if !project {
		accepted += ", accounts, categories"
	}
	return fmt.Errorf("unknown setting %s. Accepted keys are %s", key, accepted)
}

func (s Settings) validateKey(key, kind string, project bool) error {
	var value string
	switch key {
	case "harness":
		value = s.Harness
	case "model":
		value = s.Model
	case "effort":
		value = s.Effort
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
