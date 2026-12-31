package runs

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const affinityTestID = "private-native-session-af1374"

func affinityConfig(harness, category string) json.RawMessage {
	config, _ := json.Marshal(map[string]string{
		"harness": harness, "category": category, "mode": "interactive", "sandbox": "plan",
	})
	return config
}

func makeAffinitySource(t *testing.T) (*Run, string, Reservation) {
	t.Helper()
	tree := testRepo(t)
	run := testRun(t, tree, 8)
	request := Reservation{ID: "source", Tree: tree, Brief: "Implement the first change", Config: affinityConfig("claude", ""),
		Session: &SessionAdmission{}}
	if _, err := Reserve(run.ID, request); err != nil {
		t.Fatal(err)
	}
	setAffinityResponse(t, run.ID, request.ID)
	request.ID, request.Brief = "next", "Implement the second change"
	request.Session = &SessionAdmission{Predecessor: "source"}
	return run, tree, request
}

func setAffinityResponse(t *testing.T, runID, id string) {
	t.Helper()
	updateRun(t, runID, func(r *Run) error {
		task := r.Tasks[id]
		task.State = "reported"
		task.Report = "Work completed"
		task.Checkpoint(task.Start)
		entry := task.Attempts[task.Attempt]
		entry.Response = &Response{Session: affinityTestID, ReceivedAt: time.Now().UTC()}
		task.SaveAttempt(task.Attempt, entry)
		return nil
	})
}

func TestSessionAllPrivateIDs(t *testing.T) {
	t.Run("missing state", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "state")
		t.Setenv("XDG_STATE_HOME", home)
		if ids, err := AllPrivateSessionIDs(); ids != nil || err != nil {
			t.Fatalf("missing state returned %v, %v", ids, err)
		}
		if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("state directory was created or could not be checked: %v", err)
		}
	})
	t.Run("damaged sibling retains known IDs", func(t *testing.T) {
		_, tree, _ := makeAffinitySource(t)
		damaged, err := Create("aaa-damaged", tree, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(damaged.dir, ledgerName), []byte("{broken"), 0600); err != nil {
			t.Fatal(err)
		}
		if ids, err := AllPrivateSessionIDs(); !ids[affinityTestID] || !errors.Is(err, ErrLedgerLoad) {
			t.Fatalf("lookup did not retain known IDs with a bounded load error: %v, %v", ids, err)
		}
	})
}

func TestSessionAffinityInvalidations(t *testing.T) {
	tests := []struct {
		name   string
		reason SessionInvalidation
		change func(*Task, *Reservation)
	}{
		{"path", SessionWorktreeChanged, func(old *Task, _ *Reservation) { old.Session.Binding.Tree += "-moved" }},
		{"inode", SessionWorktreeChanged, func(old *Task, _ *Reservation) { old.Session.Binding.Identity.Inode++ }},
		{"branch", SessionBranchChanged, func(old *Task, _ *Reservation) { old.Session.Binding.Branch += "-changed" }},
		{"revision", SessionRevisionChanged, func(old *Task, _ *Reservation) { old.CheckpointRevision = "other" }},
		{"unverified checkpoint", SessionRevisionChanged, func(old *Task, _ *Reservation) { old.Checkpoint("") }},
		{"settings", SessionSettingsChanged, func(old *Task, _ *Reservation) { old.Session.Binding.Model = "other" }},
		{"role", SessionRoleMismatch, func(old *Task, _ *Reservation) { old.Session.Binding.Role = "review" }},
		{"review", SessionReviewIsolation, func(_ *Task, request *Reservation) { request.Config = affinityConfig("claude", "review") }},
		{"missing", SessionMissing, func(old *Task, _ *Reservation) {
			entry := old.Attempts[1]
			entry.Response.Session = "-inject"
			old.SaveAttempt(1, entry)
		}},
		{"live", SessionMissing, func(old *Task, _ *Reservation) { old.State = "active" }},
		{"expired", SessionExpired, func(old *Task, _ *Reservation) {
			entry := old.Attempts[1]
			entry.Response.ReceivedAt = time.Now().Add(-SessionIdleTTL - time.Minute)
			old.SaveAttempt(1, entry)
		}},
		{"exhausted", SessionContextExhausted, func(old *Task, _ *Reservation) { old.MarkSessionContextExhausted() }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			run, _, request := makeAffinitySource(t)
			updateRun(t, run.ID, func(r *Run) error {
				old := r.Tasks["source"]
				// Replace the pointer so ledger snapshots see changes to affinity.
				session := *old.Session
				old.Session = &session
				tc.change(old, &request)
				return nil
			})
			if _, err := Reserve(run.ID, request); !errors.Is(err, tc.reason) {
				t.Fatalf("reservation error = %v, want %s", err, tc.reason)
			}
			if tc.reason == SessionReviewIsolation {
				request.Session.FallbackFresh = true
				if _, err := Reserve(run.ID, request); !errors.Is(err, tc.reason) {
					t.Fatalf("review fallback = %v", err)
				}
			}
		})
	}
}

func TestSessionFallbackAndPrivacy(t *testing.T) {
	for _, harness := range []string{"opencode", "opencode-native", "antigravity"} {
		t.Run(harness, func(t *testing.T) {
			run, _, request := makeAffinitySource(t)
			request.Config = affinityConfig(harness, "")
			if _, err := Reserve(run.ID, request); !errors.Is(err, SessionHarnessUnsupported) {
				t.Fatalf("unsupported resume = %v", err)
			}
			request.Session.FallbackFresh = true
			saved, err := Reserve(run.ID, request)
			if err != nil {
				t.Fatal(err)
			}
			task := saved.Tasks["next"]
			body, err := os.ReadFile(task.Brief)
			if err != nil || !strings.Contains(string(body), "Session handoff") || strings.Contains(string(body), affinityTestID) ||
				task.Session.Mode != SessionFallbackFresh || task.Session.SessionID != "" || task.Session.InvalidatedReason != SessionHarnessUnsupported {
				t.Fatalf("fallback = %+v, %q, %v", task.Session, body, err)
			}
		})
	}
	run, _, request := makeAffinitySource(t)
	saved, err := Reserve(run.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(saved.dir, ledgerName)
	data, err := os.ReadFile(private)
	file, statErr := os.Stat(private)
	if err != nil || statErr != nil || file.Mode().Perm() != 0600 || !strings.Contains(string(data), `"session_id": "`+affinityTestID) {
		t.Fatalf("private ledger = %v, %v", err, statErr)
	}
	for _, value := range []any{saved.EventFeed, saved.EventPage(nil, 10), saved.Analytics()} {
		data, err := json.Marshal(value)
		if err != nil || strings.Contains(string(data), affinityTestID) || strings.Contains(string(data), "session_id") {
			t.Fatalf("private affinity in public output: %s (%v)", data, err)
		}
	}
}

func TestSessionResumeLineageAndCap(t *testing.T) {
	run, tree, request := makeAffinitySource(t)
	other, err := Create("other", tree, 8)
	if err != nil {
		t.Fatal(err)
	}
	request.Session.Predecessor = run.ID + "/source"
	first, err := Reserve(other.ID, request)
	if err != nil || first.Tasks["next"].Session.ReuseCount != 1 {
		t.Fatalf("first continuation: %v", err)
	}
	updateRun(t, other.ID, func(r *Run) error {
		if err := r.CheckSessionBrief(r.Tasks["next"], InstructionDigest(" Implement the first change \n")); err == nil {
			t.Fatal("follow-up repeated a predecessor brief")
		}
		return ErrUnchanged
	})
	setAffinityResponse(t, other.ID, "next")
	request.ID, request.Brief = "third", " Implement the first change \n"
	request.Session.Predecessor = "other/next"
	if _, err := Reserve(run.ID, request); err == nil || !strings.Contains(err.Error(), "identical") {
		t.Fatalf("repeated brief = %v", err)
	}
	request.Brief = "Implement the third change"
	second, err := Reserve(run.ID, request)
	if err != nil || second.Tasks["third"].Session.ReuseCount != 2 {
		t.Fatalf("second continuation = %v", err)
	}
	setAffinityResponse(t, run.ID, "third")
	request.ID, request.Brief, request.Session.Predecessor = "fourth", "Implement the fourth change", "source"
	if _, err := Reserve(run.ID, request); !errors.Is(err, SessionReuseLimitExceeded) {
		t.Fatalf("branching past cap = %v", err)
	}
}

func TestSessionResumeCrossRunClaim(t *testing.T) {
	run, tree, request := makeAffinitySource(t)
	other, err := Create("other", tree, 8)
	if err != nil {
		t.Fatal(err)
	}
	request.Session.Predecessor = run.ID + "/source"
	results := make(chan error, 2)
	for _, id := range []string{run.ID, other.ID} {
		go func() {
			_, err := Reserve(id, request)
			results <- err
		}()
	}
	a, b := <-results, <-results
	if a == nil {
		a, b = b, a
	}
	if !errors.Is(a, SessionMissing) || b != nil {
		t.Fatalf("concurrent claims = %v, %v", a, b)
	}
}

func TestSessionBranchingBriefLineage(t *testing.T) {
	run, tree, request := makeAffinitySource(t)
	other, err := Create("other", tree, 8)
	if err != nil {
		t.Fatal(err)
	}
	request.Session.Predecessor = run.ID + "/source"
	if _, err := Reserve(other.ID, request); err != nil {
		t.Fatal(err)
	}
	setAffinityResponse(t, other.ID, request.ID)
	request.ID = "sibling"
	if _, err := Reserve(run.ID, request); err == nil || !strings.Contains(err.Error(), "other/next") {
		t.Fatalf("sibling admission = %v", err)
	}
	digest := InstructionDigest(request.Brief)
	request.Brief = "A distinct sibling brief"
	if _, err := Reserve(run.ID, request); err != nil {
		t.Fatal(err)
	}
	updateRun(t, run.ID, func(r *Run) error {
		if err := r.CheckSessionBrief(r.Tasks[request.ID], digest); err == nil || !strings.Contains(err.Error(), "other/next") {
			t.Fatalf("sibling follow-up = %v", err)
		}
		return ErrUnchanged
	})
}

func TestSessionFreshFollowUpChecksConnectedLineage(t *testing.T) {
	run, tree, request := makeAffinitySource(t)
	bridgeTree := testRepo(t)
	other, err := Create("other", bridgeTree, 8)
	if err != nil {
		t.Fatal(err)
	}
	request.Session = &SessionAdmission{}
	request.Tree = bridgeTree
	if _, err := Reserve(other.ID, request); err != nil {
		t.Fatal(err)
	}
	const shared = "other-native-session"
	setAffinityResponse(t, other.ID, request.ID)
	updateRun(t, other.ID, func(r *Run) error {
		bridge := r.Tasks[request.ID]
		entry := bridge.Attempts[1]
		entry.PriorTurns = []ResponseTurn{{Session: affinityTestID, Turn: "first"}}
		entry.Response.Session = shared
		bridge.SaveAttempt(1, entry)
		return nil
	})
	request.Tree = tree
	for _, withSession := range []bool{false, true} {
		request.ID, request.Brief = "fresh", "A fresh task's first brief"
		request.Session = nil
		if withSession {
			request.ID, request.Session = "fresh-affinity", &SessionAdmission{}
		}
		if _, err := Reserve(run.ID, request); err != nil {
			t.Fatal(err)
		}
		updateRun(t, run.ID, func(r *Run) error {
			task := r.Tasks[request.ID]
			entry := task.Attempts[1]
			entry.Response = &Response{Session: shared}
			task.SaveAttempt(1, entry)
			err := r.CheckSessionBrief(task, InstructionDigest("Implement the first change"))
			if err == nil || !strings.Contains(err.Error(), run.ID+"/source") {
				t.Fatalf("fresh follow-up (affinity=%t) = %v", withSession, err)
			}
			return nil
		})
	}
}

func TestSessionFallbackReservationRejectsAccountDrift(t *testing.T) {
	run, _, request := makeAffinitySource(t)
	request.Session.FallbackFresh = true
	request.Session.InstructionDigest = InstructionDigest(request.Brief)
	if _, err := Reserve(run.ID, request); err != nil {
		t.Fatal(err)
	}
	updateRun(t, run.ID, func(r *Run) error {
		source := r.Tasks[request.ID]
		source.State = "failed"
		source.InvalidateSession(SessionSettingsChanged)
		return nil
	})
	request.ID = "fresh"
	request.Session.FallbackFrom = "next"
	request.Session.Predecessor = ""
	request.Session.AccountBinding = "different-binding"
	if _, err := Reserve(run.ID, request); !errors.Is(err, SessionSettingsChanged) {
		t.Fatalf("fallback account drift = %v", err)
	}
}

func TestSessionReplacementFallbackKeepsHandoffChecks(t *testing.T) {
	t.Run("reviewer retention", func(t *testing.T) {
		run, tree, request := makeAffinitySource(t)
		review := Reservation{ID: "reviewer", Tree: tree, Brief: "Review the changes", Reviews: "source",
			Config: affinityConfig("claude", ""), Session: &SessionAdmission{}}
		if _, err := Reserve(run.ID, review); err != nil {
			t.Fatal(err)
		}
		setAffinityResponse(t, run.ID, review.ID)
		request.Replaces = review.ID
		request.Session.Predecessor, request.Session.FallbackFresh = run.ID+"/"+review.ID, true
		if _, err := Reserve(run.ID, request); err == nil || !strings.Contains(err.Error(), "-reviews") {
			t.Fatalf("reviewer replacement = %v", err)
		}
	})
	t.Run("active predecessor on a different worktree", func(t *testing.T) {
		run, tree, request := makeAffinitySource(t)
		other := filepath.Join(t.TempDir(), "other")
		testGit(t, tree, "worktree", "add", "-b", "other", other)
		updateRun(t, run.ID, func(r *Run) error {
			r.Tasks["source"].State = "active"
			return nil
		})
		request.Tree, request.Replaces, request.Session.FallbackFresh = other, "source", true
		if _, err := Reserve(run.ID, request); err == nil || !strings.Contains(err.Error(), "holds its worktree") {
			t.Fatalf("active replacement = %v", err)
		}
		setAffinityResponse(t, run.ID, "source")
		saved, err := Reserve(run.ID, request)
		if err != nil {
			t.Fatal(err)
		}
		task := saved.Tasks[request.ID]
		if task.Replaces != run.ID+"/source" || task.Session.Mode != SessionFallbackFresh || task.Handoff == nil {
			t.Fatalf("replacement fallback lost handoff: %+v", task)
		}
	})
}

func TestSessionIsolationPreservesReviewBudget(t *testing.T) {
	run, tree, _ := makeAffinitySource(t)
	for _, id := range []string{"review-1", "review-2", "review-3", "review-4"} {
		request := Reservation{ID: id, Tree: tree, Brief: "Review implementation", Reviews: "source",
			Config: affinityConfig("claude", "review"), Session: &SessionAdmission{}}
		saved, err := Reserve(run.ID, request)
		if id == "review-4" {
			if err == nil || !strings.Contains(err.Error(), "3 review rounds") {
				t.Fatalf("fourth review = %v", err)
			}
			break
		}
		if err != nil || saved.Tasks[id].Session.Mode != SessionFresh {
			t.Fatalf("review %s = %v", id, err)
		}
		reportTask(t, run.ID, id)
	}
}

func TestSessionLegacyCheckpointFallback(t *testing.T) {
	run, tree, _ := makeAffinitySource(t)
	updateRun(t, run.ID, func(r *Run) error {
		task := r.Tasks["source"]
		task.Session = nil
		task.CheckpointRevision = ""
		return nil
	})
	request := Reservation{ID: "legacy-continuation", Tree: tree, Brief: "New work after an old ledger",
		Config: affinityConfig("claude", ""), Session: &SessionAdmission{Predecessor: "source"}}
	saved, err := Reserve(run.ID, request)
	if err != nil || saved.Tasks[request.ID].Session.Mode != SessionResumed {
		t.Fatalf("legacy checkpoint = %v", err)
	}
}

func TestAllPrivateSessionIDsDetectsPopulatedRunMissingLedger(t *testing.T) {
	run, _, _ := makeAffinitySource(t)
	app := filepath.Dir(run.dir)
	// Concurrent initialization (empty / run.lock only) and opencode state dir must be skipped.
	for _, dir := range []string{
		filepath.Join(app, "initializing"),
		filepath.Join(app, "opencode", "0123456789abcdef"),
	} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(app, "initializing", "run.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ids, err := AllPrivateSessionIDs()
	if err != nil || !ids["private-native-session-af1374"] {
		t.Fatalf("AllPrivateSessionIDs with opencode/initializing = (%v, %v)", ids, err)
	}

	// Moving run.json aside in an established run with artifacts must report incomplete lookup.
	sibling, err := Create("sibling", run.Repo, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibling.dir, "task-1.brief"), []byte("brief"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(sibling.dir, ledgerName)); err != nil {
		t.Fatal(err)
	}
	ids, err = AllPrivateSessionIDs()
	if err == nil || !ids["private-native-session-af1374"] {
		t.Fatalf("AllPrivateSessionIDs with missing sibling ledger = (%v, %v); want error and readable IDs", ids, err)
	}
}
