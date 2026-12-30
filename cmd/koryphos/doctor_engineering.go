package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

const (
	engineeringDetected    = "detected"
	engineeringMissing     = "missing"
	engineeringUnsupported = "unsupported"
	engineeringUnverified  = "unverified"
)

type engineeringCheck struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type engineeringHarness struct {
	Launcher                engineeringCheck            `json:"launcher"`
	EngenticWithToolsTarget string                      `json:"engentic_with_tools_target,omitempty"`
	Capabilities            map[string]engineeringCheck `json:"capabilities"`
}

type engineeringReport struct {
	Scope             string                        `json:"scope"`
	RuntimeProbed     bool                          `json:"runtime_probed"`
	Tools             map[string]engineeringCheck   `json:"tools"`
	EngenticWithTools []string                      `json:"engentic_with_tools"`
	Harnesses         map[string]engineeringHarness `json:"harnesses"`
}

var engineeringToolIDs = []string{
	"rtk", "projectmem", "codegraph", "ponytail", "principles", "caveman", "context-mode", "headroom",
}

// checkEngineering deliberately bypasses the transport and profile checks.
// Even help and version probes on third-party CLIs can initialize local state.
func checkEngineering() engineeringReport {
	home, _ := os.UserHomeDir()
	if !filepath.IsAbs(home) {
		home = ""
	}
	codex := engineeringPath("CODEX_HOME", home, ".codex")
	claude := engineeringPath("CLAUDE_CONFIG_DIR", home, ".claude")
	claudeMCP := filepath.Join(home, ".claude.json")
	if os.Getenv("CLAUDE_CONFIG_DIR") != "" {
		claudeMCP = filepath.Join(claude, ".claude.json")
	}
	xdg := engineeringPath("XDG_CONFIG_HOME", home, ".config")
	openCode := engineeringPath("OPENCODE_CONFIG_DIR", xdg, "opencode")
	openCodeV2 := engineeringPath("OPENCODE_CONFIG_DIR_V2", xdg, "opencode2")
	if os.Getenv("OPENCODE_CONFIG_DIR_V2") == "" && !engineeringDirExists(openCodeV2) {
		if legacy := filepath.Join(home, ".opencode2"); engineeringDirExists(legacy) {
			openCodeV2 = legacy
		} else {
			openCodeV2 = openCode
		}
	}
	agy := filepath.Join(home, ".gemini")

	native := newEngineeringHarness("opencode-native", "")
	native.Capabilities["engentic"] = engineeringCheck{engineeringUnsupported, "Engentic has no OpenCode Native installer target"}
	for _, tool := range engineeringToolIDs {
		native.Capabilities[tool] = engineeringCheck{engineeringUnverified, "Tokless OpenCode targets do not establish which configuration OpenCode Native loads"}
	}

	codexConfig := readEngineeringConfig(filepath.Join(codex, "config.toml"))
	codexHarness := checkEngineeringHarness("codex", "codex", filepath.Join(codex, "AGENTS.md"), filepath.Join(codex, "AGENTS.override.md"), codexConfig,
		"mcp_servers", readEngineeringConfig(filepath.Join(codex, "hooks.json")), "codex")
	codexHarness.Capabilities["headroom"] = codexConfig.check(codexConfig.data["model_provider"] == "headroom" &&
		engineeringObject(engineeringObject(codexConfig.data["model_providers"])["headroom"]) != nil,
		"Headroom provider is selected in local Codex configuration")

	claudeHarness := checkEngineeringHarness("claude", "claude-code", filepath.Join(claude, "CLAUDE.md"), "", readEngineeringConfig(claudeMCP),
		"mcpServers", readEngineeringConfig(filepath.Join(claude, "settings.json")), "claude")

	agyHooks := readEngineeringConfig(filepath.Join(agy, "config", "hooks.json"))
	agyHooks.data = engineeringObject(agyHooks.data["rtk"])
	agyHarness := checkEngineeringHarness("agy", "", filepath.Join(agy, "GEMINI.md"), "", readEngineeringConfig(filepath.Join(agy, "config", "mcp_config.json")),
		"mcpServers", agyHooks, "agy")
	agyHarness.Capabilities["engentic"] = engineeringRules(readEngineeringFile(filepath.Join(agy, "AGENTS.md")))

	v2 := checkEngineeringOpenCode(openCodeV2, true)
	if v2.Launcher.Status == engineeringMissing {
		if launcher := engineeringExecutable("opencode"); launcher.Status == engineeringDetected {
			v2.Launcher = engineeringCheck{engineeringUnverified, "opencode may launch v2; its version was not probed"}
		}
	}
	return engineeringReport{
		Scope: "Local user configuration and PATH evidence only. The opencode and opencode2 rows inspect upstream configuration targets. Project overrides, profile-selected account homes, effective integration, and service health are unverified.",
		Tools: map[string]engineeringCheck{
			"koryphos": {engineeringDetected, "running Koryphos " + version},
			"engentic": engineeringExecutable("engentic"),
			"tokless":  engineeringExecutable("tokless"),
		},
		EngenticWithTools: []string{"rtk", "projectmem", "context-mode", "codegraph"},
		Harnesses: map[string]engineeringHarness{
			"codex": codexHarness, "claude": claudeHarness, "antigravity": agyHarness,
			"opencode": checkEngineeringOpenCode(openCode, false), "opencode2": v2, "opencode-native": native,
		},
	}
}

func engineeringPath(env, base, name string) string {
	if path := os.Getenv(env); path != "" {
		return path
	}
	return filepath.Join(base, name)
}

func engineeringDirExists(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func engineeringExecutable(name string) engineeringCheck {
	path, err := exec.LookPath(name)
	switch {
	case errors.Is(err, exec.ErrDot) || (err == nil && !filepath.IsAbs(path)):
		return engineeringCheck{engineeringUnverified, name + " resolves through a relative PATH entry"}
	case err != nil:
		return engineeringCheck{engineeringMissing, name + " executable absent from PATH"}
	default:
		return engineeringCheck{engineeringDetected, name + " executable found on PATH"}
	}
}

func newEngineeringHarness(launcher, target string) engineeringHarness {
	return engineeringHarness{
		Launcher: engineeringExecutable(launcher), EngenticWithToolsTarget: target,
		Capabilities: make(map[string]engineeringCheck, len(engineeringToolIDs)+1),
	}
}

func checkEngineeringHarness(launcher, target, instructions, override string, mcp engineeringConfig, mcpKey string, hooks engineeringConfig, agent string) engineeringHarness {
	result := newEngineeringHarness(launcher, target)
	result.checkInstructions(instructions, override)
	result.checkMCP(mcp, mcp.data[mcpKey], agent)
	result.Capabilities["rtk"] = engineeringRTKHook(hooks, agent)
	result.Capabilities["headroom"] = engineeringCheck{engineeringUnverified, "effective proxy routing requires separate verification"}
	return result
}

func checkEngineeringOpenCode(dir string, v2 bool) engineeringHarness {
	launcher, target := "opencode", ""
	plugin := "tokless-rtk.ts"
	files := []string{"opencode.jsonc", "opencode.json", "config.json"}
	if v2 {
		launcher, target = "opencode2", "opencode"
		plugin = "tokless-rtk-v2.ts"
		files = append([]string{"opencode2.jsonc", "opencode2.json", "opencode2.config.json"}, files...)
	}
	result := newEngineeringHarness(launcher, target)
	result.checkInstructions(filepath.Join(dir, "AGENTS.md"), "")
	var config engineeringConfig
	if override := os.Getenv("OPENCODE_CONFIG"); override != "" && !v2 {
		config = readEngineeringConfig(override)
	} else {
		for _, name := range files {
			config = readEngineeringConfig(filepath.Join(dir, name))
			if !errors.Is(config.err, fs.ErrNotExist) {
				break
			}
		}
	}
	servers := config.data["mcp"]
	if nested, present := engineeringObject(servers)["servers"]; present && v2 {
		servers = nested
	}
	result.checkMCP(config, servers, "opencode")
	for _, key := range []string{"plugin", "plugins"} {
		plugins, _ := config.data[key].([]any)
		for _, value := range plugins {
			name, _ := value.(string)
			if name == "context-mode" || strings.HasPrefix(name, "context-mode@") {
				result.Capabilities["context-mode"] = config.check(true, "Context-Mode plugin entry found")
			}
		}
	}
	body, err := readEngineeringFile(filepath.Join(dir, "plugins", plugin))
	result.Capabilities["rtk"] = engineeringEvidence(err, strings.Contains(body, "rtk-rewrite") && strings.Contains(body, "TOKLESS_BIN"), "RTK plugin markers found")
	result.Capabilities["headroom"] = engineeringCheck{engineeringUnverified, "effective proxy routing requires separate verification"}
	return result
}

func (h engineeringHarness) checkInstructions(path, override string) {
	body, err := readEngineeringFile(path)
	if override != "" {
		overrideBody, overrideErr := readEngineeringFile(override)
		if strings.TrimSpace(overrideBody) != "" || (overrideErr != nil && !errors.Is(overrideErr, fs.ErrNotExist)) {
			body, err = overrideBody, overrideErr
		}
	}
	h.Capabilities["engentic"] = engineeringRules(body, err)
	for tool, heading := range map[string]string{
		"ponytail": "## Build Discipline (ponytail)", "caveman": "## Response Style (caveman)",
	} {
		h.Capabilities[tool] = engineeringEvidence(err, engineeringLine(body, heading), "instruction heading found")
	}
	h.Capabilities["principles"] = engineeringPrinciples(body, err)
}

var engineeringRulesMarkers = regexp.MustCompile(`(?m)^<!-- engentic:managed-rules:(start|end) -->\r?$`)

func engineeringRules(body string, err error) engineeringCheck {
	markers := engineeringRulesMarkers.FindAllStringIndex(body, 3)
	if len(markers) == 0 || err != nil {
		return engineeringEvidence(err, false, "")
	}
	if len(markers) != 2 || !strings.Contains(body[markers[0][0]:markers[0][1]], ":start") ||
		!strings.Contains(body[markers[1][0]:markers[1][1]], ":end") ||
		strings.TrimSpace(body[markers[0][1]:markers[1][0]]) == "" {
		return engineeringCheck{engineeringUnverified, "Engentic managed instruction markers do not enclose one nonempty block"}
	}
	return engineeringCheck{engineeringDetected, "Engentic managed instruction block found"}
}

func engineeringPrinciples(body string, err error) engineeringCheck {
	var seen, inSection bool
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case line == "## Principles":
			seen, inSection = true, true
		case strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## "):
			inSection = false
		case inSection && line == "### 1. Think Before Coding":
			return engineeringEvidence(err, true, "Tokless Principles instruction headings found")
		}
	}
	if seen && err == nil {
		return engineeringCheck{engineeringUnverified, "Principles heading lacks the Tokless instruction marker"}
	}
	return engineeringEvidence(err, false, "")
}

func engineeringLine(body, want string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		if strings.TrimSuffix(line, "\r") == want {
			return true
		}
	}
	return false
}

func (h engineeringHarness) checkMCP(config engineeringConfig, value any, agent string) {
	servers := engineeringObject(value)
	for _, tool := range []string{"projectmem", "codegraph", "context-mode"} {
		check := config.check(false, "")
		if config.err == nil {
			check = engineeringMCPEntry(servers, tool, agent)
			if tool == "context-mode" && check.Status != engineeringDetected {
				alias := engineeringMCPEntry(servers, "context_mode", agent)
				if alias.Status != engineeringMissing {
					check = alias
				}
			}
			if value != nil && servers == nil {
				check = engineeringCheck{engineeringUnverified, "MCP server table is not an object"}
			}
		}
		h.Capabilities[tool] = check
	}
}

func engineeringMCPEntry(servers map[string]any, name, agent string) engineeringCheck {
	value, present := servers[name]
	entry := engineeringObject(value)
	if !present || entry["enabled"] == false || entry["disabled"] == true {
		return engineeringEvidence(nil, false, "")
	}
	for _, key := range []string{"enabled", "disabled"} {
		if flag, exists := entry[key]; exists {
			if _, ok := flag.(bool); !ok {
				return engineeringCheck{engineeringUnverified, "MCP entry has an invalid enablement flag"}
			}
		}
	}
	if !engineeringMCPTransport(entry, agent) {
		return engineeringCheck{engineeringUnverified, "MCP entry has no recognized transport"}
	}
	return engineeringCheck{engineeringDetected, "enabled MCP entry found"}
}

func engineeringMCPTransport(entry map[string]any, agent string) bool {
	command, _ := entry["command"].(string)
	_, hasCommand := entry["command"]
	_, hasURL := entry["url"]
	argsValue, hasArgs := entry["args"]
	args, _ := argsValue.([]any)
	transport, typed := entry["type"]
	local := !hasURL && strings.TrimSpace(command) != "" && !strings.ContainsRune(command, 0) &&
		(!hasArgs || engineeringMCPArgs(args))
	remote := !hasCommand && !hasArgs && engineeringMCPURL(entry["url"])
	switch agent {
	case "codex":
		return !typed && (local || remote)
	case "claude":
		return (local && (!typed || transport == "stdio")) || (remote && (transport == "http" || transport == "sse"))
	case "agy":
		return !typed && local
	case "opencode":
		if transport == "remote" {
			return remote
		}
		words, _ := entry["command"].([]any)
		if transport != "local" || hasURL || hasArgs || len(words) == 0 {
			return false
		}
		first, _ := words[0].(string)
		return strings.TrimSpace(first) != "" && engineeringMCPArgs(words)
	default:
		return false
	}
}

func engineeringMCPArgs(args []any) bool {
	if args == nil {
		return false
	}
	for _, arg := range args {
		word, ok := arg.(string)
		if !ok || strings.ContainsRune(word, 0) {
			return false
		}
	}
	return true
}

func engineeringMCPURL(value any) bool {
	address, _ := value.(string)
	endpoint, err := url.Parse(address)
	return err == nil && (endpoint.Scheme == "https" || endpoint.Scheme == "http") && endpoint.Hostname() != ""
}

func engineeringRTKHook(file engineeringConfig, agent string) engineeringCheck {
	if file.err != nil {
		return file.check(false, "")
	}
	config := file.data
	if hooks := engineeringObject(config["hooks"]); hooks != nil {
		config = hooks
	}
	groups, _ := config["PreToolUse"].([]any)
	var unverified bool
	for _, group := range groups {
		entries, _ := engineeringObject(group)["hooks"].([]any)
		for _, entry := range entries {
			command, _ := engineeringObject(entry)["command"].(string)
			command = strings.TrimSpace(command)
			binary, ok := strings.CutSuffix(command, " rtk-hook "+agent)
			if (ok && engineeringToklessCommand(binary)) || (agent == "claude" && command == "rtk hook") {
				return engineeringCheck{engineeringDetected, "RTK pre-tool hook entry found"}
			}
			unverified = unverified || strings.Contains(command, "rtk-hook") || strings.Contains(command, "rtk hook")
		}
	}
	if unverified {
		return engineeringCheck{engineeringUnverified, "RTK pre-tool hook has an unrecognized command"}
	}
	return file.check(false, "")
}

var engineeringToklessPath = regexp.MustCompile(`^[a-zA-Z0-9_./ -]+$`)

func engineeringToklessCommand(word string) bool {
	if len(word) >= 2 && (word[0] == '\'' || word[0] == '"') && word[0] == word[len(word)-1] {
		word = word[1 : len(word)-1]
	} else if strings.ContainsAny(word, " \t\r\n") {
		return false
	}
	return engineeringToklessPath.MatchString(word) && (word == "tokless" || strings.HasSuffix(word, "/tokless"))
}

type engineeringConfig struct {
	data map[string]any
	err  error
}

func engineeringObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func readEngineeringConfig(path string) engineeringConfig {
	body, err := readEngineeringFile(path)
	config := engineeringConfig{err: err}
	if err != nil {
		return config
	}
	switch filepath.Ext(path) {
	case ".toml":
		_, config.err = toml.Decode(body, &config.data)
	case ".jsonc":
		config.err = json.Unmarshal([]byte(engineeringJSONC(body)), &config.data)
	default:
		config.err = json.Unmarshal([]byte(body), &config.data)
	}
	if config.err == nil && config.data == nil {
		config.err = errors.New("expected a configuration object")
	}
	return config
}

// Match complete quoted strings before skipping comments or trailing commas.
// Replacing comments with whitespace keeps invalid adjacent tokens invalid.
var engineeringJSONCTokens = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|//[^\r\n]*|/\*(?s:.*?)\*/`)
var engineeringJSONCCommas = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|,[ \t\r\n]*[}\]]`)

func engineeringJSONC(body string) string {
	body = engineeringJSONCTokens.ReplaceAllStringFunc(body, func(token string) string {
		if token[0] == '/' {
			return " "
		}
		return token
	})
	cleaned := []byte(body)
	for _, token := range engineeringJSONCCommas.FindAllStringIndex(body, -1) {
		start := token[0]
		if body[start] != ',' {
			continue
		}
		// Leave commas after an opener or another comma for json.Unmarshal to reject.
		before := strings.TrimRight(body[:start], " \t\r\n")
		if len(before) > 0 && strings.ContainsRune(`"}]0123456789el`, rune(before[len(before)-1])) {
			cleaned[start] = ' '
		}
	}
	return string(cleaned)
}

func (c engineeringConfig) check(found bool, detail string) engineeringCheck {
	return engineeringEvidence(c.err, found, detail)
}

func engineeringEvidence(err error, found bool, detail string) engineeringCheck {
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return engineeringCheck{engineeringUnverified, "local evidence could not be inspected"}
	case found:
		return engineeringCheck{engineeringDetected, detail}
	default:
		return engineeringCheck{engineeringMissing, "expected local evidence absent"}
	}
}

func readEngineeringFile(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("configuration path is not absolute")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("expected a regular file")
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return "", err
	}
	if len(data) > limit || !utf8.Valid(data) {
		return "", errors.New("unsupported configuration file contents")
	}
	return string(data), nil
}
