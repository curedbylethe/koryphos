package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEventFeedRolloverAndPaging(t *testing.T) {
	run := testRun(t, testRepo(t), 1)
	reserveTask(t, run.ID, "worker", filepath.Dir(run.Repo))
	first := run.EventPage(nil, 0).Cursor

	change := func(task *Task, i int) {
		task.State = "blocked"
		if i%2 == 1 {
			task.State = "active"
		}
		task.Blocker = fmt.Sprintf("private diagnostic %d", i)
	}
	current, err := Load(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Generate history below the cap in memory, then exercise durable
	// commits at the cap and through repeated rollover.
	worker := current.Tasks["worker"]
	before := make(map[string]Task, 1)
	const seed = EventCapacity - 2 // The reservation already produced one event.
	for i := range seed {
		before[worker.ID] = snapshotTask(worker)
		change(worker, i)
		current.appendEvents(before, current.UpdatedAt)
	}
	if err := writeRun(current.dir, current, os.Rename); err != nil {
		t.Fatal(err)
	}
	for i := seed; i < EventCapacity+8; i++ {
		_, err := UpdateTask(run.ID, "worker", func(task *Task) error {
			change(task, i)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	current, err = Load(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	feed := current.EventFeed
	if len(feed.Events) != EventCapacity || feed.RetainedFrom != 10 || feed.NextSeq != 522 {
		t.Fatalf("feed bounds: from %d, next %d, len %d", feed.RetainedFrom, feed.NextSeq, len(feed.Events))
	}
	reset := current.EventPage(&first, 1)
	if !reset.Reset || reset.ResetReason != "expired" || len(reset.Events) != 0 ||
		reset.Cursor != current.EventPage(nil, 0).Cursor {
		t.Fatalf("expired page: %+v", reset)
	}
	cursor := feed.Cursor(feed.RetainedFrom - 1)
	a := current.EventPage(&cursor, 2)
	b := current.EventPage(&cursor, 2)
	if !a.HasMore || len(a.Events) != 2 || a.Events[0].Seq != feed.RetainedFrom ||
		a.Events[1].Seq != feed.RetainedFrom+1 || !reflect.DeepEqual(a, b) {
		t.Fatalf("replayed pages: %+v, %+v", a, b)
	}
	next := current.EventPage(&a.Cursor, EventCapacity)
	if next.HasMore || len(next.Events) != EventCapacity-2 || next.Events[0].Seq != a.Events[1].Seq+1 ||
		next.Cursor != reset.Cursor {
		t.Fatalf("next page: more %t, count %d, cursor %q", next.HasMore, len(next.Events), next.Cursor)
	}
	for value, reason := range map[string]string{
		anotherRun(t, "independent", filepath.Dir(run.Repo), 1).EventPage(nil, 0).Cursor: "wrong_incarnation",
		feed.Cursor(feed.NextSeq): "invalid", "": "invalid", "0": "legacy",
	} {
		if page := current.EventPage(&value, 1); !page.Reset || page.ResetReason != reason {
			t.Errorf("cursor %q: %+v, want reset %q", value, page, reason)
		}
	}
}

func TestEventFeedLegacyBootstrapAndAtomicPublication(t *testing.T) {
	run := testRun(t, testRepo(t), 1)
	reserveTask(t, run.ID, "worker", filepath.Dir(run.Repo))
	run, err := Load(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldCursor := run.EventPage(nil, 0).Cursor

	// Model an older writer rewriting the ledger with no feed and a saved
	// blocker. Its dated reservation and blocker are not historical events.
	run.EventFeed = nil
	run.Tasks["worker"].State = "blocked"
	run.Tasks["worker"].Blocker = "/private/secret diagnostic"
	run.Tasks["worker"].Attempt = 0
	if err := writeRun(run.dir, run, os.Rename); err != nil {
		t.Fatal(err)
	}
	before, err := Load(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	page := before.EventPage(&oldCursor, 1)
	if !page.Reset || page.ResetReason != "legacy" || len(page.Events) != 0 ||
		len(page.Hints) != 1 || page.Hints[0].Attempt != 1 {
		t.Fatalf("legacy bootstrap: %+v", page)
	}
	if next := before.EventPage(&page.Cursor, 1); next.Reset || next.Cursor != page.Cursor {
		t.Fatalf("fresh bootstrap checkpoint: %+v", next)
	}
	change := func(r *Run) error {
		r.Tasks["worker"].State = "active"
		return nil
	}
	failedRename := errors.New("publication refused")
	if _, err := update(run.ID, change, func(string, string) error { return failedRename }); !errors.Is(err, failedRename) {
		t.Fatalf("rename: %v", err)
	}
	after, err := Load(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.EventFeed != nil || after.Tasks["worker"].State != "blocked" {
		t.Fatalf("failed publication updated ledger: %+v", after)
	}
	published := updateRun(t, run.ID, change)
	if events := published.EventFeed.Events; len(events) != 1 || events[0].Seq != 1 || events[0].Type != "unblocked" {
		t.Fatalf("first event after legacy bootstrap: %+v", events)
	}
	out, err := json.Marshal(page)
	if err != nil || strings.Contains(string(out), run.Repo) || strings.Contains(string(out), "secret") {
		t.Fatalf("private evidence in page: %s (%v)", out, err)
	}
}

func TestEventHintPriorityAndCommandPhases(t *testing.T) {
	run := &Run{ID: "test", Tasks: map[string]*Task{
		"a-report": {ID: "a-report", Attempt: 2, State: "reported"},
		"b-finish": {ID: "b-finish", Attempt: 1, State: "active", Terminal: json.RawMessage(`{"turn":"finished"}`)},
		"c-block":  {ID: "c-block", Attempt: 2, State: "blocked"},
		"d-unresolved": {ID: "d-unresolved", Attempt: 1, State: "uncertain",
			Command: &CommandEvidence{Execution: CommandExecution{Cleanup: "uncertain"}}},
		"e-launching": {ID: "e-launching", Attempt: 1, State: "uncertain", Command: &CommandEvidence{}},
	}}
	hints := run.EventPage(nil, 1).Hints
	var got []string
	for _, hint := range hints {
		got = append(got, hint.Task)
	}
	want := []string{"c-block", "d-unresolved", "b-finish", "a-report"}
	if !reflect.DeepEqual(got, want) || hints[1].Action != "verify_stopped_and_recover" {
		t.Fatalf("hints = %+v, want order %v", hints, want)
	}
}

func TestEventCommitUsesWaitDeadlineAfterAcquiringLock(t *testing.T) {
	run := testRun(t, testRepo(t), 1)
	reserveTask(t, run.ID, "worker", filepath.Dir(run.Repo))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	updated, err := UpdateContext(ctx, run.ID, 10*time.Millisecond, func(current *Run) error {
		// Model processing a ledger larger than the lock acquisition budget.
		time.Sleep(25 * time.Millisecond)
		current.Tasks["worker"].State = "blocked"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if events := updated.EventFeed.Events; updated.Tasks["worker"].State != "blocked" ||
		len(events) != 2 || events[1].Type != "blocked" {
		t.Fatalf("observation was not published with its transition: %+v", updated.EventFeed)
	}
}

func TestEventFeedKeepsLegacyReceiptsOutOfNewHistory(t *testing.T) {
	run := testRun(t, testRepo(t), 1)
	reserveTask(t, run.ID, "worker", filepath.Dir(run.Repo))
	run, err := Load(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	run.EventFeed = nil
	run.Tasks["worker"].SaveAttempt(1, AttemptRecord{Response: &Response{
		Attempt: 1, File: filepath.Join(run.dir, "legacy.response"), Bytes: 5,
		ReceivedAt: time.Now().UTC(), Session: "legacy",
	}})
	if err := writeRun(run.dir, run, os.Rename); err != nil {
		t.Fatal(err)
	}
	updated := updateRun(t, run.ID, func(r *Run) error {
		r.Tasks["worker"].State = "blocked"
		return nil
	})
	events := updated.EventFeed.Events
	if len(events) != 1 || events[0].Type != "blocked" || events[0].Seq != 1 {
		t.Fatalf("legacy receipt gained history: %+v", events)
	}
}
