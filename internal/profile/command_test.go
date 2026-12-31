package profile

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWorkerCommandResume(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, name := range []string{"codex", "claude"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	receiver := []string{"/bin/koryphos", "turn", "/new-state", "new-run", "new-task"}
	for _, harness := range []string{"codex", "claude"} {
		t.Run(harness, func(t *testing.T) {
			settings := Settings{Harness: harness, Model: "example", Effort: "high"}
			argv, err := WorkerCommandWithSession(settings, dir, "exact-native-id", receiver...)
			if err != nil || slices.Contains(argv, "--last") || slices.Contains(argv, "--continue") {
				t.Fatalf("resume argv = %q, %v", argv, err)
			}
			if harness == "codex" {
				if !slices.Equal(argv[1:6], []string{"resume", "-C", ".", "--approve-for-me", "-m"}) || argv[len(argv)-1] != "exact-native-id" ||
					!strings.Contains(argv[len(argv)-2], `"/new-state","new-run","new-task"`) {
					t.Fatalf("Codex resume argv = %q", argv)
				}
			} else if !slices.Equal(argv[1:7], []string{"--resume", "exact-native-id", "--model", "example", "--effort", "high"}) ||
				!strings.Contains(argv[len(argv)-1], "'/new-state' 'new-run' 'new-task'") {
				t.Fatalf("Claude resume argv = %q", argv)
			}
			for _, id := range []string{"--last", "session id", "session\u00a0id", "session\x00id", "session\tid"} {
				if _, err := WorkerCommandWithSession(settings, dir, id); err == nil || !strings.Contains(err.Error(), "session_missing") {
					t.Fatalf("invalid ID accepted: %v", err)
				}
			}
			settings.Mode = "exec"
			if _, err := WorkerCommandWithSession(settings, dir, "exact-native-id"); err == nil {
				t.Fatal("resumed an exec worker")
			}
		})
	}
	for _, harness := range []string{"opencode", "opencode-native", "antigravity", "unknown"} {
		if SupportsSessionResume(harness) {
			t.Fatalf("%s unexpectedly supports resume", harness)
		}
		if _, err := WorkerCommandWithSession(Settings{Harness: harness}, dir, "exact-native-id"); err == nil ||
			!strings.Contains(err.Error(), "harness_unsupported") {
			t.Fatalf("%s accepted resume: %v", harness, err)
		}
	}
}
