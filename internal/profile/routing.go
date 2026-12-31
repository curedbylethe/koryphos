package profile

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const InitialPhase = "initial"

// RoutePolicy is the effective user policy for one category and phase.
type RoutePolicy struct {
	Profiles           []string `json:"profiles"`
	MaxAttempts        int      `json:"max_attempts"`
	OnUnavailable      string   `json:"on_unavailable"`
	OnStartupFailure   string   `json:"on_startup_failure"`
	OnRateLimit        string   `json:"on_rate_limit"`
	OnDefect           string   `json:"on_defect"`
	OnReviewEscalation string   `json:"on_review_escalation"`
	EscalateTo         string   `json:"escalate_to,omitempty"`
}

type policyPatch map[string]any

func (cfg *config) parseRouting() error {
	cfg.categories = make(map[string][]string, len(cfg.CategoryValues))
	for _, category := range slices.Sorted(maps.Keys(cfg.CategoryValues)) {
		if category == "" {
			return fmt.Errorf("category name must be nonempty")
		}
		if err := allowedValue("category", category, categories...); err != nil {
			return err
		}
		raw := cfg.CategoryValues[category]
		if name, ok := raw.(string); ok {
			// A legacy string can select a project profile in a legacy start.
			if !identifier.MatchString(name) {
				return fmt.Errorf("category %q requires a profile name", category)
			}
			cfg.categories[category] = []string{name}
			continue
		}
		names, err := cfg.profileList(raw)
		if err != nil {
			return fmt.Errorf("category %q: %w", category, err)
		}
		cfg.categories[category] = names
	}
	cfg.policies = make(map[string]policyPatch)
	if cfg.RoutingValues != nil {
		if err := cfg.parsePolicy("", cfg.RoutingValues); err != nil {
			return err
		}
	}
	for _, category := range append([]string{""}, categories...) {
		for _, phase := range []string{InitialPhase, "remediation", "review"} {
			if !cfg.isRouted(category, phase) {
				continue
			}
			for _, name := range cfg.routePolicy(category, phase).Profiles {
				if err := cfg.requireUserProfile(name); err != nil {
					return fmt.Errorf("category %q phase %q: %w", category, phase, err)
				}
			}
			// A policy can override a list, but it does not make an invalid
			// routed category mapping valid.
			if phase == InitialPhase {
				for _, name := range cfg.categories[category] {
					if err := cfg.requireUserProfile(name); err != nil {
						return fmt.Errorf("category %q: %w", category, err)
					}
				}
			}
		}
	}
	return cfg.checkRouteCycles()
}

func (cfg config) requireUserProfile(name string) error {
	if _, ok := cfg.Profiles[name]; name != defaultName && !ok {
		return fmt.Errorf("unknown user profile %q", name)
	}
	return nil
}

func (cfg config) profileList(raw any) ([]string, error) {
	values, ok := raw.([]any)
	if !ok || len(values) == 0 {
		return nil, fmt.Errorf("profiles requires a nonempty array of profile names")
	}
	names := make([]string, 0, len(values))
	for _, raw := range values {
		name, ok := raw.(string)
		if !ok || !identifier.MatchString(name) {
			return nil, fmt.Errorf("profiles requires an array of profile names")
		}
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("duplicate profile %q", name)
		}
		if err := cfg.requireUserProfile(name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

func (cfg *config) parsePolicy(node string, table map[string]any) error {
	fields := make(policyPatch)
	for _, key := range slices.Sorted(maps.Keys(table)) {
		value := table[key]
		if subtable, ok := value.(map[string]any); ok {
			switch {
			case node == "" && (oneOf(key, categories...) || key == "remediation"):
				if err := cfg.parsePolicy(key, subtable); err != nil {
					return err
				}
				continue
			case oneOf(node, categories...) && oneOf(key, "remediation", "review"):
				if err := cfg.parsePolicy(node+"/"+key, subtable); err != nil {
					return err
				}
				continue
			}
		}
		if key == "profiles" {
			names, err := cfg.profileList(value)
			if err != nil {
				return fmt.Errorf("routing %q: %w", node, err)
			}
			fields[key] = names
			continue
		}
		if key == "max_attempts" {
			n, ok := value.(int64)
			if !ok || n <= 0 || int64(int(n)) != n {
				return fmt.Errorf("routing %q max_attempts requires a positive integer", node)
			}
			fields[key] = int(n)
			continue
		}
		var allowed []string
		switch key {
		case "on_unavailable", "on_rate_limit":
			allowed = []string{"stop", "fallback"}
		case "on_startup_failure":
			allowed = []string{"stop", "retry", "fallback"}
		case "on_defect", "on_review_escalation":
			allowed = []string{"stop", "escalate"}
		case "escalate_to":
			allowed = append(slices.Clone(categories), "remediation")
		default:
			return fmt.Errorf("unknown routing setting %q in %q", key, node)
		}
		rule, ok := value.(string)
		if !ok || !oneOf(rule, allowed...) {
			return fmt.Errorf("routing %q %s requires one of %s", node, key, strings.Join(allowed, ", "))
		}
		fields[key] = rule
	}
	if node != "" || len(fields) > 0 || len(table) == 0 {
		cfg.policies[node] = fields
	}
	return nil
}

// EscalationDestination computes the category and phase for a policy edge.
// A target matching the requested phase keeps the current category.
func (p RoutePolicy) EscalationDestination(category, phase string) (string, string) {
	if p.EscalateTo == "remediation" && phase == InitialPhase {
		phase = "remediation"
	} else if p.EscalateTo != "" && p.EscalateTo != phase {
		category = p.EscalateTo
	}
	return category, phase
}

func validateRouteDestination(category, phase string) error {
	if err := allowedValue("category", category, categories...); err != nil {
		return err
	}
	return allowedValue("phase", phase, InitialPhase, "remediation", "review")
}

func (cfg config) checkRouteCycles() error {
	type node struct{ category, phase string }
	active, done := map[node]bool{}, map[node]bool{}
	var visit func(node) error
	visit = func(from node) error {
		if active[from] {
			return fmt.Errorf("routing escalation cycle at %q", from.category+"/"+from.phase)
		}
		if done[from] {
			return nil
		}
		active[from] = true
		policy := cfg.routePolicy(from.category, from.phase)
		var phases []string
		if policy.OnDefect == "escalate" {
			phases = append(phases, "remediation")
		}
		if policy.OnReviewEscalation == "escalate" {
			phases = append(phases, "review")
		}
		// Check explicitly configured targets even with escalation disabled.
		dormant := len(phases) == 0
		if dormant && policy.EscalateTo != "" {
			phases = append(phases, from.phase)
		}
		for _, phase := range phases {
			category, phase := policy.EscalationDestination(from.category, phase)
			if err := validateRouteDestination(category, phase); err != nil {
				if dormant {
					continue // There is no enabled edge for this phase.
				}
				return fmt.Errorf("routing %q: invalid escalation destination %q: %w", from.category+"/"+from.phase, category+"/"+phase, err)
			}
			if err := visit(node{category, phase}); err != nil {
				return err
			}
		}
		delete(active, from)
		done[from] = true
		return nil
	}
	for _, category := range append([]string{""}, categories...) {
		for _, phase := range []string{InitialPhase, "remediation", "review"} {
			if err := visit(node{category, phase}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (cfg config) isRouted(category, phase string) bool {
	_, global := cfg.policies[""]
	_, local := cfg.policies[category]
	_, nested := cfg.policies[category+"/"+phase]
	_, override := cfg.policies[phase]
	raw, mapped := cfg.CategoryValues[category]
	_, legacy := raw.(string)
	return global || local || nested || (phase != InitialPhase && override) || (mapped && !legacy)
}

func (cfg config) routePolicy(category, phase string) RoutePolicy {
	policy := RoutePolicy{
		Profiles: cfg.categories[category], MaxAttempts: 1,
		OnUnavailable: "stop", OnStartupFailure: "stop", OnRateLimit: "stop",
		OnDefect: "stop", OnReviewEscalation: "stop",
	}
	if len(policy.Profiles) == 0 {
		policy.Profiles = []string{defaultName}
	}
	global := cfg.policies[""]
	policy.apply(global)
	// Category mappings take precedence over a global candidate default.
	if len(cfg.categories[category]) != 0 {
		policy.Profiles = cfg.categories[category]
	}
	if phase != InitialPhase || category == policy.EscalateTo {
		policy.EscalateTo = ""
	}
	policy.apply(cfg.policies[category])
	if phase != InitialPhase {
		// The phase can have its own edge. Re-entering the category edge would
		// immediately revisit the same phase.
		policy.EscalateTo = ""
		if names := cfg.categories[phase]; len(names) != 0 {
			policy.Profiles = names
		}
		phasePolicy, local := cfg.policies[phase], cfg.policies[category+"/"+phase]
		// An inherited escalation into this phase is spent unless the phase
		// supplies a destination or explicitly configures the outcome again.
		if phasePolicy["escalate_to"] == nil && local["escalate_to"] == nil {
			switch phase {
			case "remediation":
				policy.OnDefect = "stop"
			case "review":
				policy.OnReviewEscalation = "stop"
			}
		}
		policy.apply(phasePolicy)
		policy.apply(local)
	}
	return policy
}

func (p *RoutePolicy) apply(patch policyPatch) {
	for name, value := range patch {
		switch name {
		case "profiles":
			p.Profiles = value.([]string)
		case "max_attempts":
			p.MaxAttempts = value.(int)
		case "on_unavailable":
			p.OnUnavailable = value.(string)
		case "on_startup_failure":
			p.OnStartupFailure = value.(string)
		case "on_rate_limit":
			p.OnRateLimit = value.(string)
		case "on_defect":
			p.OnDefect = value.(string)
		case "on_review_escalation":
			p.OnReviewEscalation = value.(string)
		case "escalate_to":
			p.EscalateTo = value.(string)
		}
	}
}

type RouteRequest struct {
	Profile            *string
	Category, Phase    string
	RequireRoutedTrust bool
	Invocation, Worker Settings
}

// Candidate exposes effective settings and local evidence, without launch
// arguments, executable paths, or any account home.
type Candidate struct {
	Name             string            `json:"profile"`
	Settings         Settings          `json:"settings"`
	Sources          map[string]string `json:"sources"`
	Inherited        []string          `json:"inherited"`
	EffortPolicy     EffortPolicy      `json:"effort_policy"`
	GuidanceAdvisory bool              `json:"guidance_advisory,omitempty"`
	Checks           []Check           `json:"checks"`
	Status           string            `json:"status"`
	Reason           string            `json:"reason,omitempty"`

	binary, accountHome, binding string
	inheritedBinding             string
	homeDigest                   [sha256.Size]byte
	preflightErr                 error
}

type RoutePlan struct {
	Category         string      `json:"category"`
	Phase            string      `json:"phase"`
	Source           string      `json:"selection_source"`
	Routed           bool        `json:"routed"`
	BudgetConfigured bool        `json:"budget_configured"`
	Explicit         bool        `json:"explicit_profile"`
	Policy           RoutePolicy `json:"policy"`
	Candidates       []Candidate `json:"candidates"`

	accountHomes []string
}

// AccountHomes returns a copy of the configured account paths and canonical
// targets captured when this route plan was resolved.
func (p RoutePlan) AccountHomes() []string {
	return slices.Clone(p.accountHomes)
}

// ResolveRoute computes the launch candidates and checks them without starting
// a terminal, sending a prompt, or requesting login or approval.
func ResolveRoute(ctx context.Context, root, tree string, request RouteRequest) (RoutePlan, error) {
	plan, err := buildRoute(root, request)
	if err != nil {
		return RoutePlan{}, err
	}
	for i := range plan.Candidates {
		plan.Candidates[i].resolvePreviewHome(tree)
	}
	for i := range plan.Candidates {
		plan.Candidates[i].preflight(ctx, tree, plan.Routed, !plan.Explicit && plan.Policy.OnUnavailable == "fallback")
	}
	return plan, nil
}

func buildRoute(root string, request RouteRequest) (RoutePlan, error) {
	if err := validateRouteDestination(request.Category, request.Phase); err != nil {
		return RoutePlan{}, err
	}
	if request.Phase == "" {
		request.Phase = InitialPhase
	}
	user, project, err := readConfigs(root)
	if err != nil {
		return RoutePlan{}, err
	}
	category, phase := request.Category, request.Phase
	policy := user.routePolicy(category, phase)
	plan := RoutePlan{
		Category: category, Phase: phase, Policy: policy, Source: "default",
		Routed: request.RequireRoutedTrust || user.isRouted(category, phase), Explicit: request.Profile != nil,
		accountHomes: user.accountHomes(),
	}
	for _, node := range []string{"", category, phase, category + "/" + phase} {
		if _, ok := user.policies[node]["max_attempts"]; ok {
			plan.BudgetConfigured = true
		}
	}
	if plan.Routed || len(user.categories[category]) != 0 {
		plan.Source = "category_mapping"
	}
	if request.Profile != nil {
		name := *request.Profile
		if name == "" {
			name = defaultName
		}
		plan.Policy.Profiles = []string{name}
		plan.Source = "explicit_profile"
	}
	type account struct{ home, binding string }
	accounts := map[string]account{}
	for _, name := range plan.Policy.Profiles {
		userSettings := user.Profiles[name].withHarnessDefaults()
		if plan.Routed {
			if err := user.requireUserProfile(name); err != nil {
				return RoutePlan{}, err
			}
			if err := checkProjectIntent(name, userSettings, project.Profiles[name]); err != nil {
				return RoutePlan{}, err
			}
		}
		sources := map[string]string{}
		s, err := resolveSettings(name, user, project, request.Invocation, request.Worker, sources)
		if err != nil {
			return RoutePlan{}, err
		}
		if category != "" {
			s.Category, s.Profile = category, name
		}
		candidate := Candidate{
			Name: name, Settings: s, Sources: sources, Inherited: s.Inherited(),
			EffortPolicy: s.EffortPolicy(), GuidanceAdvisory: s.Guidance != "",
		}
		if plan.Routed && !preservesProfileIntent(userSettings, s) {
			candidate.Status, candidate.Reason = "stop", "permission_or_account_regression"
		}
		if prior, ok := accounts[s.Account]; ok {
			candidate.accountHome, candidate.binding = prior.home, prior.binding
		} else {
			home, err := user.accountHome(s.Account)
			if err != nil {
				return RoutePlan{}, err
			}
			candidate.accountHome = home
			if s.Account != "" {
				candidate.accountHome, candidate.binding = accountBinding(home)
			}
			accounts[s.Account] = account{candidate.accountHome, candidate.binding}
		}
		plan.Candidates = append(plan.Candidates, candidate)
	}
	return plan, nil
}

func checkProjectIntent(name string, user, project Settings) error {
	for _, field := range []struct{ field, trusted, proposed string }{
		{"harness", user.Harness, project.Harness}, {"model", user.Model, project.Model},
		{"effort", user.Effort, project.Effort}, {"speed", user.Speed, project.Speed},
		{"sandbox", user.Sandbox, project.Sandbox}, {"mode", user.Mode, project.Mode},
		{"skill", user.Skill, project.Skill}, {"workflow", user.Workflow, project.Workflow},
	} {
		if field.proposed != "" && field.proposed != field.trusted {
			return fmt.Errorf("project profile %q changes trusted routed setting %q", name, field.field)
		}
	}
	return nil
}

func preservesProfileIntent(base, next Settings) bool {
	if (base.Account != "" && base.Account != next.Account) ||
		(base.NativeProfile != "" && base.NativeProfile != next.NativeProfile) {
		return false
	}
	switch base.Sandbox {
	case "read-only", "plan":
		return base.Harness == next.Harness && base.Sandbox == next.Sandbox && base.NativeProfile == next.NativeProfile
	case "workspace-write":
		if oneOf(base.Harness, "opencode", "opencode-native") {
			return next.Harness == base.Harness && oneOf(next.Sandbox, "workspace-write", "read-only")
		}
		return true
	case "acceptEdits", "dontAsk":
		return next.Harness == base.Harness && oneOf(next.Sandbox, base.Sandbox, "plan")
	case "default":
		return next.Sandbox == "default" || next.Sandbox == "plan" || next.Sandbox == "read-only"
	default:
		return true
	}
}

func accountBinding(home string) (string, string) {
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		return home, ""
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return home, ""
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return home, ""
	}
	digest := sha256.New()
	fmt.Fprintf(digest, "%s\x00%d\x00%d", canonical, stat.Dev, stat.Ino)
	// Detect changes in the local credentials and configuration without
	// reading either file. A provider quota assertion is separate evidence.
	for _, name := range []string{"auth.json", "config.toml"} {
		info, err := os.Stat(filepath.Join(canonical, name))
		if os.IsNotExist(err) {
			fmt.Fprintf(digest, "\x00%s:absent", name)
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return canonical, ""
		}
		file, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return canonical, ""
		}
		fmt.Fprintf(digest, "\x00%s:%d:%d:%d:%d", name, file.Dev, file.Ino, info.Size(), info.ModTime().UnixNano())
	}
	for _, name := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
		if os.Getenv(name) != "" {
			return canonical, ""
		}
	}
	return canonical, fmt.Sprintf("%x", digest.Sum(nil))
}

// Binding identifies a verified local account scope without exposing its path.
func (c Candidate) Binding() string { return c.binding }

func (c Candidate) InheritedBinding() string { return c.inheritedBinding }

// TransitionBlock checks the fully overlaid settings of a substitute against
// the previous authorized settings. Only an explicit, verifiable adapter
// configuration can authorize an automatic substitution.
func (c Candidate) TransitionBlock(previous Settings, previousBinding string) string {
	switch {
	case c.Settings.Harness != previous.Harness:
		return "cross_harness_permissions_unverified"
	case previousBinding == "" || c.binding != previousBinding || c.Settings.Account != previous.Account:
		return "account_continuity_unverified"
	case !preservesProfileIntent(previous, c.Settings) ||
		c.Settings.Harness != "codex" || c.Settings.NativeProfile != "" ||
		c.Settings.Mode != "interactive" || previous.Mode != "interactive" ||
		c.Settings.Sandbox != "read-only" || previous.Sandbox != "read-only":
		return "permission_continuity_unverified"
	default:
		return ""
	}
}

// PhaseBlock checks an explicitly approved phase change. The manager approves
// the new phase's configured profile, while account and permission constraints
// still carry forward.
func (c Candidate) PhaseBlock(previous Settings, previousBinding, previousInheritedBinding string) string {
	if previous.Account != c.Settings.Account {
		return "account_continuity_unverified"
	}
	if !preservesProfileIntent(previous, c.Settings) || previous.Harness != c.Settings.Harness ||
		previous.NativeProfile != c.Settings.NativeProfile || previous.Mode != c.Settings.Mode {
		return "permission_continuity_unverified"
	}
	if previous.Account != "" && (previousBinding == "" || previousBinding != c.binding) {
		return "account_continuity_unverified"
	}
	if previous.Account == "" && previous.Harness == "codex" {
		if c.inheritedBinding == "" || previousInheritedBinding != c.inheritedBinding {
			return "account_continuity_unverified"
		}
	}
	return ""
}

func (c *Candidate) resolvePreviewHome(tree string) {
	home := c.accountHome
	if home == "" && c.Settings.Harness == "codex" {
		home = os.Getenv("CODEX_HOME")
		if home == "" {
			if userHome, err := os.UserHomeDir(); err == nil {
				home = filepath.Join(userHome, ".codex")
			}
		}
	}
	if home != "" {
		if !filepath.IsAbs(home) && tree != "" {
			home = tree + string(filepath.Separator) + home
		}
		if canonical, err := filepath.EvalSymlinks(home); err == nil {
			home = canonical
			if c.accountHome == "" {
				c.accountHome = canonical
			}
		}
	}
	if c.Settings.Harness == "codex" && c.Settings.Account == "" && c.accountHome != "" {
		_, c.inheritedBinding = accountBinding(c.accountHome)
	}
	c.homeDigest = sha256.Sum256([]byte(home))
}

func (c Candidate) PreviewToken() string {
	public, _ := json.Marshal(c)
	digest := sha256.New()
	digest.Write(public)
	digest.Write([]byte("\x00" + c.binary + "\x00" + c.binding))
	digest.Write(c.homeDigest[:])
	return fmt.Sprintf("%x", digest.Sum(nil))
}

func (c Candidate) PreflightError() error { return c.preflightErr }

// VerifyBinding rechecks identity at the already resolved location without
// resolving a user alias again.
func (c Candidate) VerifyBinding() error {
	if c.binding != "" {
		_, current := accountBinding(c.accountHome)
		if current != c.binding {
			return fmt.Errorf("profile %q account binding changed after preflight", c.Name)
		}
	}
	return nil
}

func (c Candidate) VerifyInheritedBinding(expected string) error {
	if expected == "" || c.SessionBinding() != expected {
		return fmt.Errorf("profile %q inherited account binding changed after preflight", c.Name)
	}
	return nil
}

// SessionBinding identifies the resolved Codex home, including the default account.
func (c Candidate) SessionBinding() string {
	if c.Settings.Harness != "codex" {
		return ""
	}
	if c.Settings.Account != "" {
		return c.binding
	}
	if c.accountHome != "" {
		_, digest := accountBinding(c.accountHome)
		return digest
	}
	return ""
}

func (c Candidate) WorkerCommand(dir string, receiver ...string) ([]string, error) {
	return c.WorkerCommandWithSession(dir, "", receiver...)
}

func (c Candidate) WorkerCommandWithSession(dir, sessionID string, receiver ...string) ([]string, error) {
	if err := validateResume(c.Settings, sessionID); err != nil {
		return nil, err
	}
	if c.Status != "eligible" {
		return nil, fmt.Errorf("profile %q cannot launch: %s", c.Name, c.Reason)
	}
	if err := c.VerifyBinding(); err != nil {
		return nil, err
	}
	return commandWithBinding(c.Settings, dir, ".", "", receiver, c.binary, c.accountHome, sessionID)
}

func (c Candidate) CheckLiveModel(ctx context.Context, dir string) Check {
	return CheckAntigravityModel(ctx, dir, c.binary, c.Settings.Model)
}
