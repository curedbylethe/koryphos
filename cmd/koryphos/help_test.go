package main

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestCommandHelp(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	commands := []string{
		"", "help", "version", "init", "doctor", "profiles", "profiles list",
		"skill", "skill install", "run", "run create", "status", "resume", "worker",
		"worker start", "worker send", "worker wait", "worker inspect", "worker result",
		"worker report", "worker review", "worker retire", "turn",
		"run create absent", "worker start absent", "worker start absent task",
		"worker wait absent task -timeout 1s", "doctor -profile absent",
	}
	for _, command := range commands {
		for _, option := range []string{"-h", "--help"} {
			t.Run(strings.TrimSpace(command+" "+option), func(t *testing.T) {
				args := append(strings.Fields(command), option)
				code, stdout, stderr := invoke(terminalAPI{}, args...)
				if code != 0 || stderr != "" || !strings.HasPrefix(stdout, "koryphos "+commandName(command)) ||
					strings.Count(stdout, "\n") < 2 {
					t.Fatalf("%v = (%d, %q, %q)", args, code, stdout, stderr)
				}
			})
		}
	}
	for command, want := range map[string][]string{
		"":              {"Exit codes", "  124"},
		"profiles list": {"-details", "-tree string"},
		"worker start":  {"-worker-effort", "-brief", "-category string", "overrides the category mapping", `default "default"`, `default "current"`, "default false"},
		"worker wait":   {"-timeout duration", "default 30s"},
		"run create":    {"-limit int", "use the default profile concurrency"},
		"worker result": {"-attempt int", "default 0"},
	} {
		_, stdout, _ := invoke(terminalAPI{}, append(strings.Fields(command), "-h")...)
		for _, text := range want {
			if !strings.Contains(stdout, text) {
				t.Errorf("%s help is missing %q", command, text)
			}
		}
	}
	if code, stdout, stderr := invoke(terminalAPI{}, "init"); code != 1 || stdout != "" || stderr == "" {
		t.Fatalf("init without Git = (%d, %q, %q)", code, stdout, stderr)
	}
	for _, dir := range []string{".", os.Getenv("XDG_CONFIG_HOME"), os.Getenv("XDG_STATE_HOME")} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("help changed %s: %v, %v", dir, entries, err)
		}
	}
}

func TestHelpFlagValue(t *testing.T) {
	set := flags("test")
	value := set.String("value", "", "a flag value")
	if err := parse(set, []string{"-value", "--help"}); err != nil || *value != "--help" {
		t.Fatalf("help passed as a value = %q, %v", *value, err)
	}
}

func commandName(example string) string {
	words := strings.Fields(example)
	if len(words) >= 2 {
		switch words[0] {
		case "worker", "skill", "run", "profiles", "command":
			return strings.Join(words[:2], " ")
		}
	}
	if len(words) != 0 && !strings.HasPrefix(words[0], "-") {
		return words[0]
	}
	return ""
}

func TestDocumentedCommands(t *testing.T) {
	root := os.DirFS("../..")
	examples := regexp.MustCompile("(?m)^koryphos [^\\n]+|`koryphos [^`\\n]+`")
	options := regexp.MustCompile(`(?:^|[[:space:]])(--?[a-z][a-z-]*)\b`)
	for _, pattern := range []string{"README.md", "docs/*.md", "cmd/koryphos/skill/*.md", "cmd/koryphos/skill/references/*.md"} {
		paths, err := fs.Glob(root, pattern)
		if err != nil || len(paths) == 0 {
			t.Fatalf("find %s: %v", pattern, err)
		}
		for _, path := range paths {
			data, err := fs.ReadFile(root, path)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range examples.FindAllString(string(data), -1) {
				command := strings.TrimPrefix(strings.Trim(line, "`"), "koryphos ")
				name := commandName(command)
				code, stdout, _ := invoke(terminalAPI{}, append(strings.Fields(name), "-h")...)
				if code != 0 || !strings.HasPrefix(stdout, "koryphos "+name) {
					t.Errorf("%s: unknown command %q", path, line)
					continue
				}
				for _, match := range options.FindAllStringSubmatch(command, -1) {
					option := strings.TrimLeft(match[1], "-")
					if option != "h" && option != "help" && !strings.Contains(stdout, "\n  -"+option+" ") {
						t.Errorf("%s: unknown flag %q in %q", path, match[1], line)
					}
				}
			}
		}
	}
}
