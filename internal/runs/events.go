package runs

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const EventCapacity = 512
const eventVersion = 1

type EventFeed struct {
	Incarnation  string  `json:"incarnation"`
	Version      int     `json:"version"`
	NextSeq      uint64  `json:"next_seq"`
	RetainedFrom uint64  `json:"retained_from"`
	Events       []Event `json:"events"`
}

type Event struct {
	Seq    uint64    `json:"seq"`
	Type   string    `json:"type"`
	At     time.Time `json:"at"`
	Source string    `json:"source"`
	Item
}

// Item is a projection of supervision evidence with a fixed set of fields.
type Item struct {
	Task      string `json:"task"`
	Attempt   int    `json:"attempt"`
	Kind      string `json:"kind"`
	State     string `json:"state"`
	Condition string `json:"condition,omitempty"`
	Dialog    string `json:"dialog,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
	Cleanup   string `json:"cleanup,omitempty"`
	ExitCode  *int   `json:"exit_code,omitempty"`
}

type Hint struct {
	Item
	Action string `json:"action"`
}

type EventPage struct {
	SchemaVersion int     `json:"schema_version"`
	Run           string  `json:"run"`
	Cursor        string  `json:"cursor"`
	HasMore       bool    `json:"has_more"`
	Reset         bool    `json:"reset"`
	ResetReason   string  `json:"reset_reason"`
	Items         []Item  `json:"items"`
	Events        []Event `json:"events"`
	Hints         []Hint  `json:"hints"`
}

// Only the normalized status fields are used. Terminal identity and free-form
// dialog descriptions stay in the ledger.
type eventTerminal struct {
	Dispatch string `json:"dispatch"`
	Turn     string `json:"turn"`
	Status   string `json:"status"`
	Kind     string `json:"kind"`
	Exit     *int   `json:"exit"`
}

func taskEventTerminal(task Task) (record eventTerminal) {
	_ = json.Unmarshal(task.Terminal, &record)
	return record
}

func (record eventTerminal) finished() string {
	switch record.Turn {
	case "finished", "error", "ended":
		return record.Turn
	}
	return ""
}

func newEventFeed() *EventFeed {
	return &EventFeed{Incarnation: rand.Text(), Version: eventVersion, NextSeq: 1, RetainedFrom: 1, Events: []Event{}}
}

func (feed *EventFeed) usable() bool {
	return feed != nil && feed.Version == eventVersion && feed.Incarnation != "" &&
		feed.RetainedFrom > 0 && feed.NextSeq >= feed.RetainedFrom &&
		len(feed.Events) <= EventCapacity && feed.NextSeq-feed.RetainedFrom == uint64(len(feed.Events))
}

func (r *Run) appendEvents(before map[string]Task, at time.Time) {
	var events []Event
	for _, id := range slices.Sorted(maps.Keys(r.Tasks)) {
		old := before[id]
		task := r.Tasks[id]
		events = r.appendTaskEvents(events, old, task)
	}
	if len(events) == 0 {
		return
	}
	if !r.EventFeed.usable() {
		r.EventFeed = newEventFeed()
	}
	feed := r.EventFeed
	for i := range events {
		events[i].Seq, events[i].At = feed.NextSeq, at
		feed.NextSeq++
	}
	feed.Events = append(feed.Events, events...)
	if drop := len(feed.Events) - EventCapacity; drop > 0 {
		feed.Events = slices.Clone(feed.Events[drop:])
	}
	feed.RetainedFrom = feed.NextSeq - uint64(len(feed.Events))
}

func (r *Run) appendTaskEvents(events []Event, old Task, task *Task) []Event {
	start := len(events)
	item := taskItem(task)
	add := func(kind, source string) {
		events = append(events, Event{Type: kind, Source: source, Item: item})
	}
	oldState := old.State
	if old.Attempt != task.Attempt {
		if old.Attempt > 0 && task.Command == nil {
			events = appendArchivedCompletion(events, old, task)
		}
		add("reserved", "ledger")
		oldState = ""
	}
	if task.Command != nil {
		var previous CommandEvidence
		if old.Command != nil {
			previous = *old.Command
		}
		current := task.Command
		if previous.StartedAt.IsZero() && !current.StartedAt.IsZero() {
			add("command_started", "command")
		}
		if previous.Execution.FinishedAt.IsZero() && !current.Execution.FinishedAt.IsZero() {
			add("command_finalized", "command")
		}
		if previous.Execution.Cleanup != "operator_confirmed" && current.Execution.Cleanup == "operator_confirmed" {
			add("command_recovered", "command")
		}
		if oldState != "reviewed" && task.State == "reviewed" {
			add("command_accepted", "ledger")
		}
	} else {
		previous, terminal := taskEventTerminal(old), taskEventTerminal(*task)
		if old.Attempt != task.Attempt {
			previous = eventTerminal{}
		}
		timing := task.Attempts[task.Attempt].Evidence.Timing
		priorTiming := old.Attempts[task.Attempt].Evidence.Timing
		if (previous.Dispatch != "sending" && terminal.Dispatch == "sending") ||
			(priorTiming.DispatchAt.IsZero() && !timing.DispatchAt.IsZero()) {
			add("dispatched", "ledger")
		}
		if (previous.Dispatch != "submitted" && terminal.Dispatch == "submitted") ||
			(priorTiming.Delivered.At.IsZero() && !timing.Delivered.At.IsZero()) {
			source := "transport"
			if timing.Delivered.Source == "response" {
				source = "response"
			}
			add("delivered", source)
		}
		oldItem := taskItem(&old)
		if item.Condition == "blocked" && (oldItem.Condition != item.Condition || oldItem.Dialog != item.Dialog) {
			add("blocked", "terminal")
		}
		if old.Attempt == task.Attempt && (oldItem.Condition == "blocked" || oldItem.Condition == "uncertain") && task.State == "active" {
			add("unblocked", "ledger")
		}
		if (item.Condition == "uncertain" || item.Condition == "worker_failed") && oldItem.Condition != item.Condition {
			add("attention", "ledger")
		}
		oldReceipt := old.Attempts[task.Attempt]
		receipt := task.Attempts[task.Attempt].Response
		receiptWrite := receipt != nil && !sameReceipt(oldReceipt.Response, receipt)
		replayed := receiptWrite && r.replayedReceipt(oldReceipt, receipt)
		if outcome := terminal.finished(); outcome != "" && outcome != previous.finished() && !replayed {
			source := "terminal"
			if receiptWrite {
				source = "response"
			}
			add("turn_finished", source)
		}
		for _, attempt := range slices.Sorted(maps.Keys(task.Attempts)) {
			response := task.Attempts[attempt].Response
			prior := old.Attempts[attempt]
			if response == nil || sameReceipt(prior.Response, response) ||
				(attempt == task.Attempt && replayed) ||
				(attempt != task.Attempt && r.replayedReceipt(prior, response)) {
				continue
			}
			receipt := Item{Task: task.ID, Attempt: attempt, Kind: "worker", Condition: "response_received"}
			if attempt == task.Attempt {
				receipt.State = task.State
			}
			events = append(events, Event{Type: "response_received", Source: "response", Item: receipt})
		}
		if (oldState != "reported" && task.State == "reported") ||
			(task.Report != "" && (old.Attempt != task.Attempt || old.Report == "")) {
			add("reported", "ledger")
		}
		if oldState != "reviewed" && task.State == "reviewed" {
			add("reviewed", "ledger")
		}
		if oldState != "retired" && task.State == "retired" {
			add("retired", "ledger")
		}
		if (item.Condition == "ready_to_send" || (item.Condition == "ready_to_report" && !replayed)) &&
			(old.Attempt != task.Attempt || oldItem.Condition != item.Condition) &&
			!slices.ContainsFunc(events[start:], func(event Event) bool {
				return event.Attempt == item.Attempt && event.Condition == item.Condition
			}) {
			add(item.Condition, "terminal")
		}
	}
	if oldState != "stale" && task.State == "stale" {
		add("stale", "ledger")
	}
	return events
}

func appendArchivedCompletion(events []Event, old Task, task *Task) []Event {
	before := old.Attempts[old.Attempt].Evidence.Outcome
	archived := task.Attempts[old.Attempt].Evidence.Outcome
	outcome := (eventTerminal{Turn: archived.Turn}).finished()
	if outcome == "" || archived.Turn == before.Turn || outcome == taskEventTerminal(old).finished() {
		return events
	}
	return append(events, Event{Type: "turn_finished", Source: "terminal", Item: Item{
		Task: task.ID, Attempt: old.Attempt, Kind: "worker", State: archived.State,
		Condition: "turn_finished", Outcome: outcome,
	}})
}

func sameReceipt(previous, current *Response) bool {
	return previous != nil && previous.Attempt == current.Attempt && previous.File == current.File &&
		previous.Bytes == current.Bytes && previous.ReceivedAt.Equal(current.ReceivedAt) &&
		previous.identity() == current.identity()
}

func (r *Run) replayedReceipt(prior AttemptRecord, current *Response) bool {
	if current.Turn != "" {
		return prior.HasTurn(current.identity())
	}
	previous := prior.Response
	if previous == nil || previous.Attempt != current.Attempt || previous.identity() != current.identity() ||
		previous.Bytes != current.Bytes {
		return false
	}
	// Without a turn ID, matching content is the only replay evidence beyond
	// the receipt metadata, which the hook rewrites on each delivery.
	oldText, oldErr := r.ResponseText(*previous)
	newText, newErr := r.ResponseText(*current)
	return oldErr == nil && newErr == nil && oldText == newText
}

func dialogKind(kind string) string {
	switch kind {
	case "question", "permission", "trust":
		return kind
	default:
		return "dialog"
	}
}

func taskItem(task *Task) Item {
	item := Item{Task: task.ID, Attempt: task.Attempt, Kind: "worker", State: task.State}
	if command := task.Command; command != nil {
		item.Kind = "command"
		result := command.Execution
		item.ExitCode = result.ExitCode
		switch result.Cleanup {
		case "confirmed", "uncertain", "operator_confirmed":
			item.Cleanup = result.Cleanup
		}
		switch result.Failure {
		case "preflight", "postflight", "setup", "spawn", "supervisor", "capture", "unknown", "timeout", "cancelled", "signal", "exit":
			item.Outcome = result.Failure
		}
		switch task.State {
		case "stale":
			item.Condition = "stale"
		case "uncertain":
			item.Condition = "command_launching"
			if command.hasUnresolvedCleanup() {
				item.Condition = "cleanup_unresolved"
			}
		case "active":
			item.Condition = "command_running"
		case "failed":
			item.Condition = "command_failed"
		case "completed":
			item.Condition = "ready_to_accept"
		}
		return item
	}

	terminal := taskEventTerminal(*task)
	item.Outcome = terminal.finished()
	if terminal.Status == "exited" {
		item.ExitCode = terminal.Exit
	}
	switch task.State {
	case "stale":
		item.Condition = "stale"
	case "failed":
		item.Condition = "worker_failed"
	case "blocked":
		item.Condition, item.Dialog = "blocked", dialogKind(terminal.Kind)
	case "uncertain":
		item.Condition = "uncertain"
	case "active":
		switch {
		case terminal.Dispatch == "pending" && terminal.Status == "idle":
			item.Condition = "ready_to_send"
		case item.Outcome == "error" || item.Outcome == "ended":
			item.Condition = "turn_finished"
		case item.Outcome == "finished" && terminal.Status == "idle" && task.Attempts[task.Attempt].Response != nil:
			item.Condition = "ready_to_report"
		case item.Outcome == "finished":
			item.Condition = "turn_finished"
		}
	case "reported":
		item.Condition = "ready_to_review"
	}
	return item
}

func itemHint(item Item) (priority int, action string) {
	switch item.Condition {
	case "blocked":
		return 1, "resolve_dialog"
	case "uncertain", "stale":
		return 1, "inspect_or_resume"
	case "cleanup_unresolved":
		return 1, "verify_stopped_and_recover"
	case "worker_failed":
		return 1, "inspect_worker_result"
	case "turn_finished":
		return 2, "inspect_worker_result"
	case "command_failed":
		return 2, "inspect_command_result"
	case "ready_to_send":
		return 3, "send_pending_brief"
	case "ready_to_report":
		return 3, "report_worker_result"
	case "ready_to_review":
		return 3, "review_worker_report"
	case "ready_to_accept":
		return 3, "inspect_and_accept_command"
	}
	return 0, ""
}

// Cursor returns the opaque checkpoint for a sequence in this feed.
func (feed *EventFeed) Cursor(seq uint64) string {
	return fmt.Sprintf("%d.%s.%d", eventVersion, feed.Incarnation, seq)
}

// EventPage reads a non-consuming page. A nil cursor bootstraps the current
// view, and an explicitly empty cursor is invalid.
func (r *Run) EventPage(since *string, limit int) EventPage {
	page := EventPage{
		SchemaVersion: eventVersion, Run: r.ID,
		Items: []Item{}, Events: []Event{}, Hints: []Hint{},
	}
	for _, id := range slices.Sorted(maps.Keys(r.Tasks)) {
		item := taskItem(r.Tasks[id])
		if _, action := itemHint(item); action != "" {
			page.Items = append(page.Items, item)
			page.Hints = append(page.Hints, Hint{Item: item, Action: action})
		}
	}
	// The input is already ordered by task ID. There is one item per current attempt.
	slices.SortStableFunc(page.Hints, func(a, b Hint) int {
		left, _ := itemHint(a.Item)
		right, _ := itemHint(b.Item)
		return left - right
	})
	feed := r.EventFeed
	if feed.usable() {
		page.Cursor = feed.Cursor(feed.NextSeq - 1)
	} else {
		// A read-only bootstrap of a legacy ledger has a versioned
		// checkpoint of its own. It expires when the first event is saved.
		key := sha256.Sum256([]byte(r.ID + "/" + r.CreatedAt.UTC().Format(time.RFC3339Nano)))
		page.Cursor = fmt.Sprintf("%d.bootstrap-%x.0", eventVersion, key[:16])
		if since != nil && *since == page.Cursor {
			return page
		}
	}
	if since != nil {
		page.ResetReason = feed.readPage(&page, *since, limit)
		page.Reset = page.ResetReason != ""
	}
	return page
}

func (feed *EventFeed) readPage(page *EventPage, cursor string, limit int) string {
	if cursor == "0" {
		return "legacy"
	}
	parts := strings.SplitN(cursor, ".", 4)
	if len(parts) != 3 || parts[0] != "1" || !validName.MatchString(parts[1]) {
		return "invalid"
	}
	seq, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil || strconv.FormatUint(seq, 10) != parts[2] {
		return "invalid"
	}
	switch {
	case feed == nil:
		return "legacy"
	case !feed.usable():
		return "invalid"
	case parts[1] != feed.Incarnation:
		return "wrong_incarnation"
	case seq < feed.RetainedFrom-1:
		return "expired"
	case seq >= feed.NextSeq:
		return "invalid"
	}
	if limit <= 0 || limit > EventCapacity {
		limit = EventCapacity
	}
	start := int(seq - (feed.RetainedFrom - 1))
	end := min(start+limit, len(feed.Events))
	if end > start {
		page.Events = slices.Clone(feed.Events[start:end])
		page.Cursor = feed.Cursor(page.Events[len(page.Events)-1].Seq)
	}
	page.HasMore = end < len(feed.Events)
	return ""
}
