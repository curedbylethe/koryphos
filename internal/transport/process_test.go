package transport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const testStart = "Tue Dec 29 11:52:29 2026"

func fakePS(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ps")
	script := "#!/bin/sh\n[ \"$LC_ALL\" = C ] && [ \"$TZ\" = UTC ] && [ \"$*\" = '-o lstart= -p 123' ] || exit 99\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTerminalProcessIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, reply, ps string
		code            int
		want            ProcessIdentity
	}{
		{"recorded", `{"pid":123}`, "echo '  " + testStart + " '", 0, ProcessIdentity{123, testStart}},
		{"cmux failure", `{"pid":123}`, "exit 99", 1, ProcessIdentity{}},
		{"missing PID", `{}`, "exit 99", 0, ProcessIdentity{}},
		{"unavailable start", `{"pid":123}`, "exit 1", 0, ProcessIdentity{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := useFake(t, fakeStep{
				Args: []string{"--json", "terminal", id, "process", "show"}, Stdout: tc.reply, Exit: tc.code,
			})
			if got := cli(path).processIdentity(id, fakePS(t, tc.ps)); got != tc.want {
				t.Fatalf("process identity = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestProcessGone(t *testing.T) {
	identity := ProcessIdentity{123, testStart}
	for _, tc := range []struct {
		name, ps   string
		gone, fail bool
	}{
		{"same process", "echo '" + testStart + "'", false, false},
		{"reused PID", "echo 'Tue Dec 29 11:53:29 2026'", true, false},
		{"missing PID", "exit 1", true, false},
		{"failure with stderr", "echo denied >&2; exit 1", false, true},
		{"failure with stdout", "echo '" + testStart + "'; exit 1", false, true},
		{"failure without output", "exit 2", false, true},
		{"empty success", "exit 0", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gone, err := identity.gone(fakePS(t, tc.ps))
			if gone != tc.gone || (err != nil) != tc.fail {
				t.Fatalf("gone = %t, %v, want %t (error: %t)", gone, err, tc.gone, tc.fail)
			}
		})
	}
}

func TestProcessGoneContext(t *testing.T) {
	identity := ProcessIdentity{123, testStart}
	ps := fakePS(t, "/bin/sleep 1\nexit 1")
	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancel()
		start := time.Now()
		gone, err := identity.goneContext(ctx, ps)
		if elapsed := time.Since(start); gone || !errors.Is(err, context.DeadlineExceeded) || elapsed >= 350*time.Millisecond {
			t.Fatalf("gone = %t, %v after %s, want deadline error promptly", gone, err, elapsed)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		start := time.Now()
		gone, err := identity.goneContext(ctx, ps)
		if elapsed := time.Since(start); gone || !errors.Is(err, context.Canceled) || elapsed >= 350*time.Millisecond {
			t.Fatalf("gone = %t, %v after %s, want cancellation error promptly", gone, err, elapsed)
		}
	})
}
