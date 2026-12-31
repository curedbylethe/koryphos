package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/curedbylethe/koryphos/internal/runs"
	"github.com/curedbylethe/koryphos/internal/transport"
)

func TestWorkerReviewRounds(t *testing.T) {
	for _, sizes := range [][]int{{1, 1, 1}, {3}, {2, 1}, {1, 2}} {
		t.Run(strconv.Itoa(sizes[0])+"-"+strconv.Itoa(len(sizes)), func(t *testing.T) {
			f := fixture(t, 6)
			// Each brief is answered at once, so the sequence grows with every send.
			sends := 0
			f.terminal.start = func(name, _, _, _, _ string, _ []string) (transport.Terminal, error) {
				return transport.Terminal{ID: name, Status: "idle"}, nil
			}
			f.terminal.inspect = func(terminal transport.Terminal, pending bool) (transport.Terminal, error) {
				return sample{state: "done", seq: strconv.Itoa(10 + 2*sends)}.observe(terminal, pending)
			}
			f.terminal.send = func(terminal transport.Terminal, _ string, _ time.Duration) (transport.Terminal, error) {
				sends++
				return terminal, nil
			}
			start := func(task string, options ...string) []string {
				return append([]string{"worker", "start", "run", task, "-brief", f.brief, "-sandbox", "read-only", "-concurrency", "6"}, options...)
			}
			send := func(task string, attempt int) []string {
				return []string{"worker", "send", "run", task, "-brief", nextBrief(t, f.brief, attempt), "-next", strconv.Itoa(attempt)}
			}
			mustInvoke(t, f.terminal, start("implementation")...)
			for i, attempts := range sizes {
				task := "reviewer-" + strconv.Itoa(i)
				mustInvoke(t, f.terminal, start(task, "-reviews", "implementation")...)
				for n := 2; n <= attempts; n++ {
					mustInvoke(t, f.terminal, send(task, n)...)
				}
				if got := mustTask(t, task); got.Reviews != "implementation" || got.Objective != "run/implementation" || got.Attempt != attempts {
					t.Fatalf("reviewer = %+v", got)
				}
			}
			objective := readObjective(t, "run")
			if objective.RoundsUsed != 3 || objective.Budget != 3 || objective.CurrentTask != "run/implementation" ||
				objective.AcceptedRevision != "" || objective.Current != nil {
				t.Fatalf("objective at budget = %+v", objective)
			}
			dir, err := runs.Dir("run")
			if err != nil {
				t.Fatal(err)
			}
			before := readTestFile(t, filepath.Join(dir, "run.json"))
			last := len(sizes) - 1
			startExtra := start("extra", "-reviews", "implementation")
			sendExtra := send("reviewer-"+strconv.Itoa(last), sizes[last]+1)
			for _, args := range [][]string{startExtra, sendExtra} {
				for _, options := range [][]string{nil, {"-over-budget", ""}, {"-over-budget", " \t"}} {
					code, _, stderr := invoke(f.terminal, append(args, options...)...)
					if code == 0 {
						t.Fatalf("accepted extra round without a reason: %v", args)
					}
					for _, part := range []string{"run/implementation", "used 3 review rounds", "decide on the findings", "simplify", "narrow the scope", "record follow-ups", "escalate", "-over-budget"} {
						if !strings.Contains(strings.ToLower(stderr), part) {
							t.Fatalf("budget error lacks %q: %s", part, stderr)
						}
					}
				}
			}
			if after := readTestFile(t, filepath.Join(dir, "run.json")); !bytes.Equal(before, after) {
				t.Fatal("a refused round changed the ledger")
			}
			extra, taskID := startExtra, "extra"
			if last == 0 {
				extra, taskID = sendExtra, "reviewer-0"
			}
			mustInvoke(t, f.terminal, append(extra, "-over-budget", "Confirm a release blocker")...)
			want := runs.ExtraRound{Round: 4, Reason: "Confirm a release blocker"}
			if task := mustTask(t, taskID); len(task.ExtraRounds) != 1 || task.ExtraRounds[0] != want {
				t.Fatalf("ledger override = %+v", task.ExtraRounds)
			}
			objective = readObjective(t, "run")
			if objective.RoundsUsed != 4 || len(objective.ExtraRounds) != 1 || objective.ExtraRounds[0] != want {
				t.Fatalf("objective past budget = %+v", objective)
			}
			if task := mustTask(t, "implementation"); task.State != "active" || task.Reviewed != "" {
				t.Fatalf("the budget changed implementation state: %+v", task)
			}
		})
	}
}

func TestStatusObjectiveGitEvidence(t *testing.T) {
	f := fixture(t, 4)
	f.terminal.start = blockedTestWorker
	checkWorkerResult(t, f.terminal, 3, "implementation", "dialog", "worker", "start", "run", "implementation", "-brief", f.brief)
	if _, err := runs.Update("run", func(r *runs.Run) error {
		task := r.Tasks["implementation"]
		task.State, task.Report = "reported", "Ready"
		return r.Review(task.ID, f.revision)
	}); err != nil {
		t.Fatal(err)
	}
	dir, err := runs.Dir("run")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "run.json")
	before := readTestFile(t, path)
	current := readObjective(t, "run")
	if current.AcceptedRevision != f.revision || current.Current == nil || !*current.Current {
		t.Fatalf("accepted objective = %+v", current)
	}
	f.git(t, "commit", "--allow-empty", "-m", "After acceptance")
	stale := readObjective(t, "run")
	if stale.AcceptedRevision != f.revision || stale.Current == nil || *stale.Current {
		t.Fatalf("objective after a new commit = %+v", stale)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho 'fixture Git failure' >&2\nexit 42\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	unknown := readObjective(t, "run")
	if unknown.AcceptedRevision != f.revision || unknown.Current != nil || !strings.Contains(unknown.CurrentError, "fixture Git failure") {
		t.Fatalf("objective after a failed Git probe = %+v", unknown)
	}
	if after := readTestFile(t, path); !bytes.Equal(before, after) {
		t.Fatal("status changed run.json")
	}
}

func TestStatusWithDamagedOtherRun(t *testing.T) {
	f := fixture(t, 4)
	f.terminal.start = blockedTestWorker
	checkWorkerResult(t, f.terminal, 3, "implementation", "dialog", "worker", "start", "run", "implementation", "-brief", f.brief)
	mustInvoke(t, f.terminal, "run", "create", "damaged")
	damaged, err := runs.Dir("damaged")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := runs.Dir("run")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "run.json")
	before := readTestFile(t, path)
	const marker = "secret-session-marker"
	var ledger map[string]json.RawMessage
	if err := json.Unmarshal(before, &ledger); err != nil {
		t.Fatal(err)
	}
	ledger["id"] = json.RawMessage(`"damaged"`)
	for _, tc := range []struct {
		field, value, class string
	}{
		{"tasks", `{"sibling":{"id":"sibling","state":"` + marker + `"}}`, "invalid ledger state"},
		{"created_at", `"` + marker + `"`, "invalid ledger format"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			original := ledger[tc.field]
			ledger[tc.field] = json.RawMessage(tc.value)
			raw, err := json.Marshal(ledger)
			ledger[tc.field] = original
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(damaged, "run.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			want := `load run "damaged": ` + tc.class
			code, stdout, stderr := invoke(f.terminal, "status", "run")
			var status runStatus
			if err := json.Unmarshal([]byte(stdout), &status); code != 0 || stderr != "" || err != nil ||
				status.Run == nil || status.ID != "run" || status.Tasks["implementation"] == nil || status.Objectives != nil ||
				status.ObjectivesError != want || strings.Contains(stdout, marker) {
				t.Fatalf("status = (%d, %s, %q), decode error %v", code, stdout, stderr, err)
			}
			code, stdout, stderr = invoke(f.terminal, "worker", "start", "run", "reviewer", "-brief", f.brief, "-reviews", "implementation")
			if code != 1 || stdout != "" || strings.TrimSpace(stderr) != want {
				t.Fatalf("reviewer start = (%d, %s, %q)", code, stdout, stderr)
			}
			code, stdout, stderr = invoke(f.terminal, "turn", os.Getenv("XDG_STATE_HOME"), "run", "implementation",
				codexPayload(t, "session", "turn", "response"))
			if code != 0 || stdout != "" || strings.TrimSpace(stderr) != "cannot store turn: "+want {
				t.Fatalf("turn = (%d, %s, %q)", code, stdout, stderr)
			}
			_, loadErr := runs.PrivateSessionIDs("run")
			if pub, ok := runs.PublicLedgerLoadError(errors.Join(loadErr, transport.ErrIdentity)); ok || pub != "" {
				t.Fatalf("mixed error qualified as ledger-only: %q", pub)
			}
		})
	}
	if after := readTestFile(t, path); !bytes.Equal(before, after) {
		t.Fatal("status or the refused review changed run.json")
	}
}

func TestStatusWithDamagedOtherRunRedactsPrivateSessionInID(t *testing.T) {
	f := sessionFixture(t, "read-only")
	id := "damaged-" + privateSession
	mustInvoke(t, f.terminal, "run", "create", id)
	damaged, err := runs.Dir(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(damaged, "run.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	const want = `load run "damaged-[redacted session]": invalid ledger format`
	code, stdout, stderr := invoke(f.terminal, "status", "run")
	var status runStatus
	if err := json.Unmarshal([]byte(stdout), &status); code != 0 || stderr != "" || err != nil ||
		status.ObjectivesError != want || strings.Contains(stdout, privateSession) {
		t.Fatalf("status = (%d, %s, %q), decode %v", code, stdout, stderr, err)
	}
	code, stdout, stderr = invoke(f.terminal, "worker", "start", "run", "reviewer", "-brief", f.brief, "-reviews", "task")
	if code != 1 || stdout != "" || strings.TrimSpace(stderr) != want {
		t.Fatalf("reviewer start = (%d, %s, %q)", code, stdout, stderr)
	}
}

func readObjective(t *testing.T, runID string) runs.ObjectiveStatus {
	t.Helper()
	code, stdout, stderr := invoke(terminalAPI{}, "status", runID)
	var status struct {
		runs.Run
		Objectives []runs.ObjectiveStatus `json:"objectives"`
	}
	if err := json.Unmarshal([]byte(stdout), &status); code != 0 || err != nil ||
		status.ID != runID || status.Repo == "" || status.Limit < 1 || status.CreatedAt.IsZero() ||
		status.UpdatedAt.IsZero() || len(status.Tasks) == 0 || len(status.Objectives) != 1 {
		t.Fatalf("status = (%d, %s, %q), decode error %v", code, stdout, stderr, err)
	}
	return status.Objectives[0]
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
