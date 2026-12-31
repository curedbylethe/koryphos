package runs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	codexReader  = `{"harness":"codex","sandbox":"read-only"}`
	claudeReader = `{"harness":"claude","sandbox":"plan"}`
	writerConfig = `{"harness":"codex","sandbox":"workspace-write"}`
	agyPlanner   = `{"harness":"antigravity","sandbox":"plan"}`
)

func anotherRun(t *testing.T, id, repo string, limit int) *Run {
	t.Helper()
	r, err := Create(id, repo, limit)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func requireHolder(t *testing.T, err error, runID, taskID, state string) {
	t.Helper()
	want := fmt.Sprintf("run %q task %q (%s) holds its worktree and must be reported, retired or stopped first", runID, taskID, state)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("reservation error = %v, want %q", err, want)
	}
}

func TestWorktreeAccess(t *testing.T) {
	repo := testRepo(t)
	for _, tc := range []struct {
		name, first, next string
		sameRun, share    bool
	}{
		{name: "writers in one run", first: writerConfig, next: writerConfig, sameRun: true},
		{name: "writers across runs", first: writerConfig, next: writerConfig},
		{name: "reader after writer", first: writerConfig, next: codexReader},
		{name: "writer after reader", first: claudeReader, next: writerConfig},
		{name: "Codex and Claude readers", first: codexReader, next: claudeReader, share: true},
		{name: "Antigravity planners in one run", first: agyPlanner, next: agyPlanner, sameRun: true},
		{name: "Antigravity cannot share with readers", first: claudeReader, next: agyPlanner},
		{name: "reader after Antigravity", first: agyPlanner, next: codexReader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := testRun(t, repo, 3)
			next := first
			if !tc.sameRun {
				next = anotherRun(t, "reserve.lock", repo, 3)
			}
			started, err := Reserve(first.ID, Reservation{ID: "holder", Tree: repo, Config: []byte(tc.first)})
			if err != nil {
				t.Fatal(err)
			}
			wantAccess := readAccess
			if tc.first == writerConfig || tc.first == agyPlanner {
				wantAccess = writeAccess
			}
			if access := started.Tasks["holder"].Access; access != wantAccess {
				t.Fatalf("access = %q, want %q", access, wantAccess)
			}
			limit := 3
			if tc.sameRun {
				limit = 1
			}
			_, err = Reserve(next.ID, Reservation{ID: "next", Tree: repo, Config: []byte(tc.next), Limit: limit})
			if tc.share {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				requireHolder(t, err, first.ID, "holder", "reserved")
			}
		})
	}
}

func TestWorktreeHolderStates(t *testing.T) {
	repo := testRepo(t)
	r := testRun(t, repo, 4)
	other := anotherRun(t, "other", repo, 4)
	reserveTask(t, r.ID, "holder", repo)
	for _, tc := range []struct {
		state, from string
		holds       bool
	}{
		{state: "reserved", holds: true},
		{state: "active", holds: true},
		{state: "uncertain", holds: true},
		{state: "blocked", holds: true},
		{state: "reported"},
		{state: "reviewed"},
		{state: "failed"},
		{state: "stale", from: "reserved", holds: true},
		{state: "stale", from: "active", holds: true},
		{state: "stale", from: "uncertain", holds: true},
		{state: "stale", from: "blocked", holds: true},
		{state: "stale", from: "reported"},
		{state: "stale", from: "reviewed"},
		{state: "stale", from: "failed"},
	} {
		t.Run(tc.state+"/"+tc.from, func(t *testing.T) {
			updateRun(t, r.ID, func(r *Run) error {
				r.Tasks["holder"].State, r.Tasks["holder"].StaleFrom = tc.state, tc.from
				return nil
			})
			_, err := Reserve(other.ID, Reservation{ID: "next", Tree: repo})
			if tc.holds {
				requireHolder(t, err, r.ID, "holder", tc.state)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			updateRun(t, other.ID, func(r *Run) error {
				delete(r.Tasks, "next")
				return nil
			})
		})
	}
}

func TestWorktreeAliases(t *testing.T) {
	repo := testRepo(t)
	root := filepath.Join(t.TempDir(), "Worktree")
	testGit(t, repo, "worktree", "add", "-b", "worker", root)
	r := testRun(t, repo, 4)
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	task := reserveTask(t, r.ID, "holder", link)
	if task.Tree != root {
		canonical, err := filepath.EvalSymlinks(root)
		if err != nil || task.Tree != canonical {
			t.Fatalf("stored tree = %q, want %q (%v)", task.Tree, canonical, err)
		}
	}
	_, err := Reserve(r.ID, Reservation{ID: "second", Tree: root})
	requireHolder(t, err, r.ID, task.ID, "reserved")

	t.Run("case-insensitive spelling", func(t *testing.T) {
		lowercase := filepath.Join(filepath.Dir(task.Tree), "worktree")
		if _, err := os.Stat(lowercase); os.IsNotExist(err) {
			t.Skip("test filesystem is case-sensitive")
		} else if err != nil {
			t.Fatal(err)
		}
		updateRun(t, r.ID, func(r *Run) error {
			r.Tasks[task.ID].Tree = lowercase
			return nil
		})
		_, err := Reserve(r.ID, Reservation{ID: "second", Tree: root})
		requireHolder(t, err, r.ID, task.ID, "reserved")
	})

	missing := filepath.Join(t.TempDir(), "missing")
	if !samePath(missing, missing) || samePath(missing, strings.ToUpper(missing)) {
		t.Fatal("missing trees must compare by stored path")
	}
}

func TestWorktreeOwnershipScansLedgers(t *testing.T) {
	repo, foreign := testRepo(t), testRepo(t)
	r := testRun(t, repo, 4)
	other := anotherRun(t, "foreign", foreign, 4)
	reserveTask(t, other.ID, "holder", foreign)
	updateRun(t, other.ID, func(r *Run) error {
		// The path named in the older ledger may now hold another repository.
		r.Tasks["holder"].Tree = repo
		return nil
	})
	_, err := Reserve(r.ID, Reservation{ID: "next", Tree: repo})
	requireHolder(t, err, other.ID, "holder", "reserved")
	updateRun(t, other.ID, func(r *Run) error {
		r.Tasks["holder"].Tree = foreign
		return nil
	})
	empty := filepath.Join(filepath.Dir(r.dir), "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	reserveTask(t, r.ID, "local", repo)
	if err := os.WriteFile(filepath.Join(other.dir, ledgerName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Reserve(r.ID, Reservation{ID: "next", Tree: repo})
	if err == nil || !strings.Contains(err.Error(), `run "foreign"`) {
		t.Fatalf("damaged foreign ledger error = %v", err)
	}
}

func TestLegacyWorktreeAccess(t *testing.T) {
	repo := testRepo(t)
	for _, tc := range []struct {
		name, config string
		share        bool
	}{
		{name: "Codex", config: codexReader, share: true},
		{name: "Claude", config: claudeReader, share: true},
		{name: "unknown", config: `{"sandbox":"unrecognized"}`},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRun(t, repo, 3)
			reserveTask(t, r.ID, "original", repo)
			updateRun(t, r.ID, func(r *Run) error {
				r.Tasks["original"].Access = ""
				r.Tasks["original"].Config = []byte(tc.config)
				return nil
			})
			loaded, err := Load(r.ID)
			if err != nil || loaded.Tasks["original"].Access != "" {
				t.Fatalf("load legacy ledger = %+v, %v", loaded, err)
			}
			_, err = Reserve(r.ID, Reservation{ID: "reader", Tree: repo, Config: []byte(codexReader)})
			if tc.share {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				requireHolder(t, err, r.ID, "original", "reserved")
			}
		})
	}
}

func TestConcurrentWorktreeOwnership(t *testing.T) {
	repo := testRepo(t)
	for round := 0; round < 5; round++ {
		first := testRun(t, repo, 20)
		second := anotherRun(t, "second", repo, 20)
		runs := []*Run{first, second}
		start := make(chan struct{})
		results := make(chan error, 20)
		var group sync.WaitGroup
		for i := 0; i < cap(results); i++ {
			group.Add(1)
			go func() {
				defer group.Done()
				<-start
				_, err := Reserve(runs[i%len(runs)].ID, Reservation{ID: fmt.Sprintf("task-%02d", i), Tree: repo})
				results <- err
			}()
		}
		close(start)
		group.Wait()
		close(results)
		owners := 0
		for err := range results {
			if err == nil {
				owners++
			} else if !strings.Contains(err.Error(), "holds its worktree") {
				t.Errorf("round %d: unexpected error: %v", round, err)
			}
		}
		persisted := 0
		for _, run := range runs {
			loaded, err := Load(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			persisted += len(loaded.Tasks)
		}
		if owners != 1 || persisted != 1 {
			t.Fatalf("round %d: got %d successful and %d persisted reservations", round, owners, persisted)
		}
	}
}
