package profile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type CheckResult struct {
	Profile          string        `json:"profile"`
	Settings         Settings      `json:"settings"`
	Inherited        []string      `json:"inherited"`
	EffortPolicy     EffortPolicy  `json:"effort_policy"`
	GuidanceAdvisory bool          `json:"guidance_advisory,omitempty"`
	Checks           []Check       `json:"checks"`
	AccountQuota     *AccountQuota `json:"account_quota,omitempty"`
}

type AccountQuota struct {
	Scope  string       `json:"scope"`
	Status string       `json:"status"`
	Source string       `json:"source"`
	Reason string       `json:"reason"`
	Detail string       `json:"detail"`
	Groups []QuotaGroup `json:"groups,omitempty"`
}

type QuotaGroup struct {
	Name    string        `json:"name"`
	Buckets []QuotaBucket `json:"buckets"`
}

type QuotaBucket struct {
	ID                string   `json:"id"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction,omitempty"`
	ResetTime         string   `json:"reset_time,omitempty"`
}

type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

const (
	ok         = "ok"
	failed     = "failed"
	unverified = "unverified"
)

// CheckProfile resolves one profile and checks it without launching a session.
func CheckProfile(ctx context.Context, root, name string) (CheckResult, error) {
	if name == "" {
		name = defaultName
	}
	user, project, err := readConfigs(root)
	if err != nil {
		return CheckResult{}, err
	}
	settings, err := resolve(name, user, project, Settings{}, Settings{})
	if err != nil {
		return CheckResult{}, err
	}
	result := CheckResult{
		Profile: name, Settings: settings, Inherited: settings.Inherited(),
		EffortPolicy: settings.EffortPolicy(), GuidanceAdvisory: settings.Guidance != "",
	}
	binary, err := Executable(settings.Harness)
	found := err == nil
	executable := Check{"executable", failed, "executable not found on PATH"}
	login := Check{"login", unverified, "login check unavailable"}
	if found {
		executable = Check{"executable", ok, "executable found on PATH"}
		home := user.Accounts[settings.Account]
		switch settings.Harness {
		case "codex":
			login = codexLogin(ctx, root, binary, home)
		case "claude":
			login = claudeLogin(ctx, root, binary)
		case "antigravity":
			login = antigravityLogin(ctx, root, binary)
		case "opencode", "opencode-native":
			login = opencodeLogin(ctx, root, binary, settings.Harness)
		}
	} else if settings.Harness == "antigravity" {
		executable.Detail = "install the Antigravity CLI and put agy on PATH"
	} else if settings.Harness == "opencode-native" {
		executable.Detail = "install OpenCode Native and put opencode-native on PATH"
	}
	model := Check{"model", unverified, "model check unavailable"}
	effort := Check{"effort", unverified, "effort check unavailable"}
	speed := Check{"speed", unverified, "speed check unavailable"}
	if found && settings.Harness == "codex" && settings.Model != "" {
		model, effort, speed = codexModelChecks(ctx, root, binary, user.Accounts[settings.Account], settings)
	}
	if found && settings.Harness == "antigravity" {
		model = CheckAntigravityModel(ctx, root, binary, settings.Model)
	}
	if found && oneOf(settings.Harness, "opencode", "opencode-native") && settings.Model != "" {
		model, effort = opencodeModelChecks(ctx, root, binary, settings)
	}
	result.Checks = []Check{executable, login, model, effort, speed}
	for i := range result.Checks {
		if oneOf(result.Checks[i].Name, result.Inherited...) {
			result.Checks[i].Status, result.Checks[i].Detail = unverified, "inherited from the harness"
		}
	}
	switch {
	case !found:
		result.AccountQuota = &AccountQuota{Scope: "account_quota", Status: "unavailable",
			Reason: "executable_missing", Detail: "account quota check requires the harness executable"}
	case settings.Harness != "antigravity":
		result.AccountQuota = &AccountQuota{Scope: "account_quota", Status: "unavailable",
			Reason: "no_native_noninteractive_quota_probe", Detail: "account quota check is unavailable for this harness"}
	default:
		result.AccountQuota = checkAntigravityQuota(ctx, root, binary)
	}
	return result, nil
}

var (
	quotaGroupName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)
	quotaBucketID  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,47}$`)
	quotaWindow    = regexp.MustCompile(`(?i)^([0-9]+(m|min|h|hr|d|w)|hourly|daily|weekly|monthly)$`)
	quotaSensitive = regexp.MustCompile(`(?i)bearer|basic|token|secret|password|apikey|api_key|api-key|sk-|ghp_|gho_|ya29\.|aiza|xox|error|failed|unauthorized|forbidden|exception`)
)

func checkAntigravityQuota(parent context.Context, root, binary string) *AccountQuota {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	quota := &AccountQuota{Scope: "account_quota", Status: unverified, Source: "agy usage --json",
		Reason: "probe_failed", Detail: "could not check account quota"}
	data, err := checkCommand(ctx, root, binary, "", "--no-server", "usage", "--json").Output()
	if err != nil || ctx.Err() != nil {
		return quota
	}
	var reply struct {
		Status  string
		Command struct {
			Name string
			Data struct {
				Groups []QuotaGroup
			}
		}
	}
	quota.Reason = "unrecognized_payload"
	if json.Unmarshal(data, &reply) != nil || reply.Command.Name != "usage" {
		return quota
	}
	if reply.Status == "ERROR" {
		quota.Status, quota.Reason, quota.Detail = "unavailable", "unsupported_auth_or_account", "account quota is unavailable for this authentication or account"
		return quota
	}
	if reply.Status != "SUCCESS" || reply.Command.Data.Groups == nil {
		return quota
	}
	for _, group := range reply.Command.Data.Groups {
		if !quotaGroupName.MatchString(group.Name) || quotaSensitive.MatchString(group.Name) || group.Buckets == nil {
			return quota
		}
		for _, bucket := range group.Buckets {
			if !quotaBucketID.MatchString(bucket.ID) || quotaSensitive.MatchString(bucket.ID) || !quotaWindow.MatchString(bucket.Window) {
				return quota
			}
			if fraction := bucket.RemainingFraction; fraction != nil &&
				(math.IsNaN(*fraction) || math.IsInf(*fraction, 0) || *fraction < 0 || *fraction > 1) {
				return quota
			}
			if bucket.ResetTime != "" {
				if _, err := time.Parse(time.RFC3339, bucket.ResetTime); err != nil {
					return quota
				}
			}
		}
	}
	quota.Status, quota.Reason, quota.Detail = ok, "", "account-level quota only; not per-attempt consumption or monetary cost"
	quota.Groups = reply.Command.Data.Groups
	return quota
}

func checkCommand(ctx context.Context, dir, binary, home string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = dir
	// A child that retains the output pipe must not hang the check.
	cmd.WaitDelay = 100 * time.Millisecond
	if home != "" {
		cmd.Env = append(cmd.Environ(), "CODEX_HOME="+home)
	}
	return cmd
}

func codexLogin(parent context.Context, dir, binary, home string) Check {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	err := checkCommand(ctx, dir, binary, home, "login", "status").Run()
	if ctx.Err() == nil {
		if err == nil {
			return Check{"login", ok, "signed in"}
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			return Check{"login", failed, "Codex login status failed"}
		}
	}
	return Check{"login", unverified, "could not check Codex login"}
}

func claudeLogin(parent context.Context, dir, binary string) Check {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	data, _ := checkCommand(ctx, dir, binary, "", "auth", "status").Output()
	var status struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if ctx.Err() != nil || json.Unmarshal(data, &status) != nil || status.LoggedIn == nil {
		return Check{"login", unverified, "could not check Claude login"}
	}
	if *status.LoggedIn {
		return Check{"login", ok, "signed in"}
	}
	return Check{"login", failed, "not signed in"}
}

// opencodeLogin only proves stored credentials exist. Environment-provided
// credentials are indistinguishable here and stay unverified, never failed.
func opencodeLogin(parent context.Context, dir, binary, harness string) Check {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	data, err := checkCommand(ctx, dir, binary, "", "auth", "list").Output()
	if ctx.Err() == nil && err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "stored") {
				return Check{"login", ok, "credentials stored"}
			}
		}
	}
	return Check{"login", unverified, fmt.Sprintf("could not verify %s login. Run %s auth list", harness, harness)}
}

// opencodeModelChecks matches the provider/model base against the harness
// catalog. Effort is a model variant the harness itself validates at launch:
// an unavailable variant fails the launch explicitly, so doctor reports the
// variant as launch-checked instead of guessing from a partial local catalog.
func opencodeModelChecks(parent context.Context, dir, binary string, settings Settings) (Check, Check) {
	model := Check{"model", unverified, "could not check the model catalog"}
	effort := Check{"effort", unverified, "effort check unavailable"}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	data, err := checkCommand(ctx, dir, binary, "", "models").Output()
	if err != nil || ctx.Err() != nil {
		return model, effort
	}
	base, _, _ := settings.opencodeModelRef()
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == base {
			found = true
			break
		}
	}
	if !found {
		model = Check{"model", failed, fmt.Sprintf("model %q is not in the %s catalog. Run %s models to list models", base, settings.Harness, settings.Harness)}
		return model, effort
	}
	model = Check{"model", ok, "model found in the harness catalog"}
	variant := settings.Effort
	if variant == "" {
		variant = modelVariant(settings.Model)
	}
	if variant != "" {
		effort = Check{"effort", unverified, fmt.Sprintf("%s validates variant %q for %s at launch", settings.Harness, variant, base)}
	}
	return model, effort
}

func antigravityLogin(parent context.Context, dir, binary string) Check {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	err := checkCommand(ctx, dir, binary, "", "login", "--status").Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return Check{"login", ok, "signed in"}
	case ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() > 0:
		return Check{"login", failed, "Antigravity login status failed. Run agy login --status"}
	default:
		return Check{"login", unverified, "could not check Antigravity login. Run agy login --status"}
	}
}

// CheckAntigravityModel verifies the requested ID before the TUI can fall back.
func CheckAntigravityModel(parent context.Context, dir, binary, id string) Check {
	check := checkAntigravityModel(parent, dir, binary, id)
	if check.Status == unverified {
		check.Status = failed
	}
	return check
}

func checkAntigravityModel(parent context.Context, dir, binary, id string) Check {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	data, err := checkCommand(ctx, dir, binary, "", "--no-server", "--output-format", "json", "models").Output()
	var catalog struct {
		Status  string
		Command struct {
			Name string
			Data struct {
				Models []struct{ ID string }
			}
		}
	}
	if err != nil || ctx.Err() != nil || json.Unmarshal(data, &catalog) != nil ||
		catalog.Status != "SUCCESS" || catalog.Command.Name != "models" || catalog.Command.Data.Models == nil {
		return Check{"model", unverified, fmt.Sprintf("cannot verify Antigravity model %q. Run agy --output-format json models to check CLI and account availability", id)}
	}
	for _, entry := range catalog.Command.Data.Models {
		if entry.ID == id {
			return Check{"model", ok, "exact model ID found in the Antigravity catalog"}
		}
	}
	return Check{"model", failed, fmt.Sprintf("Antigravity model %q is unavailable. Select an exact ID from agy models", id)}
}

type codexModel struct {
	Slug    string `json:"slug"`
	Efforts []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
	SpeedTiers []string `json:"additional_speed_tiers"`
}

func codexModelChecks(parent context.Context, dir, binary, home string, settings Settings) (Check, Check, Check) {
	model := Check{"model", unverified, "Codex model catalog unavailable or unrecognized"}
	effort := Check{"effort", unverified, "could not verify effort for the selected model"}
	speed := Check{"speed", unverified, "could not verify speed for the selected model"}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	data, err := checkCommand(ctx, dir, binary, home, "debug", "models").Output()
	var catalog struct {
		Models []codexModel `json:"models"`
	}
	if err != nil || ctx.Err() != nil || json.Unmarshal(data, &catalog) != nil || catalog.Models == nil {
		return model, effort, speed
	}
	for _, entry := range catalog.Models {
		if entry.Slug == "" {
			return model, effort, speed
		}
	}
	for _, entry := range catalog.Models {
		if entry.Slug != settings.Model {
			continue
		}
		model = Check{"model", ok, "model found in the Codex catalog"}
		if settings.Effort != "" && entry.Efforts != nil {
			effort = Check{"effort", failed, "effort is not listed for the selected model"}
			for _, level := range entry.Efforts {
				if level.Effort == "" {
					effort = Check{"effort", unverified, "Codex effort list is unrecognized"}
					break
				}
				if level.Effort == settings.Effort {
					effort = Check{"effort", ok, "effort is listed for the selected model"}
				}
			}
		}
		switch {
		case settings.Speed == "normal":
			// Codex accepts the default tier independently of additional tiers.
			speed = Check{"speed", ok, "normal tier is supported"}
		case settings.Speed == "fast" && entry.SpeedTiers != nil && !oneOf("", entry.SpeedTiers...):
			speed = Check{"speed", failed, "fast tier is not listed for the selected model"}
			if oneOf("fast", entry.SpeedTiers...) {
				speed = Check{"speed", ok, "fast tier is listed for the selected model"}
			}
		}
		return model, effort, speed
	}
	model = Check{"model", failed, "model not found in the Codex catalog"}
	return model, effort, speed
}

// preflight checks static launch requirements and, for routed Antigravity
// candidates, the same non-inference catalog used by a live launch.
func (c *Candidate) preflight(ctx context.Context, tree string, routed, checkCapabilities bool) {
	c.Checks = []Check{}
	if c.Status == "stop" {
		c.Checks = append(c.Checks, Check{"permissions", failed, c.Reason})
		return
	}
	if c.Settings.Mode == "exec" {
		c.Status, c.Reason = "stop", "unsupported_launch_mode"
		c.preflightErr = errors.New("exec mode is unavailable in v0.1.0")
		return
	}
	binary, err := Executable(c.Settings.Harness)
	if err != nil {
		c.Status, c.Reason = "stop", "executable_unverified"
		c.preflightErr = err
		if errors.Is(err, exec.ErrNotFound) {
			if executableAbsent(c.Settings.Harness) {
				c.Status, c.Reason = "unavailable", "executable_missing"
			} else {
				c.Reason = "executable_access_unverified"
			}
		}
		c.Checks = append(c.Checks, Check{"executable", failed, c.Reason})
		return
	}
	c.binary = binary
	c.Checks = append(c.Checks, Check{"executable", ok, "executable found on PATH"})
	if _, err := commandWithBinding(c.Settings, tree, ".", "", nil, binary, c.accountHome); err != nil {
		c.Status, c.Reason, c.preflightErr = "stop", "invalid_launch_settings", err
		return
	}
	if c.Settings.Harness == "antigravity" {
		if !routed {
			c.Checks = append(c.Checks, Check{"model", unverified, "checked on live launch"})
		} else {
			model := checkAntigravityModel(ctx, tree, binary, c.Settings.Model)
			switch model.Status {
			case ok:
				c.Checks = append(c.Checks, model)
			case failed:
				c.Status, c.Reason = "unavailable", "model_unavailable"
				c.Checks = append(c.Checks, Check{"model", failed, c.Reason})
				return
			default:
				c.Status, c.Reason = "stop", "model_unverified"
				c.Checks = append(c.Checks, Check{"model", unverified, c.Reason})
				return
			}
		}
	}
	if checkCapabilities && c.Settings.Harness == "codex" && c.Settings.Model != "" {
		model, effort, speed := codexModelChecks(ctx, tree, binary, c.accountHome, c.Settings)
		checks := []Check{model}
		if c.Settings.Effort != "" {
			checks = append(checks, effort)
		}
		if c.Settings.Speed != "" && c.Settings.Speed != "normal" {
			checks = append(checks, speed)
		}
		c.Checks = append(c.Checks, checks...)
		if model.Status == failed || effort.Status == failed || speed.Status == failed {
			c.Status, c.Reason = "unavailable", "required_capability_unavailable"
			return
		}
		for _, check := range checks {
			if check.Status != ok {
				c.Status, c.Reason = "stop", "required_capability_unverified"
				return
			}
		}
	}
	c.Checks = append(c.Checks, Check{"login", unverified, "checked by the harness at launch"})
	c.Status = "eligible"
}

// LookPath can hide a non-executable file or inaccessible PATH entry behind
// ErrNotFound. Only confirmed absence permits an unavailable fallback.
func executableAbsent(harness string) bool {
	name := harness
	if harness == "antigravity" {
		name = "agy"
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			dir = "."
		}
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}
