package runs

import (
	"cmp"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"time"
)

type analytics struct {
	SchemaVersion  int               `json:"schema_version"`
	Run            string            `json:"run"`
	LedgerWall     durationSummary   `json:"creation_to_last_update"`
	Execution      executionSummary  `json:"execution"`
	Workers        workerAnalytics   `json:"workers"`
	Verification   commandAnalytics  `json:"verification"`
	Groups         []workerGroup     `json:"groups"`
	Utilization    workerUtilization `json:"worker_utilization"`
	DependencyWait string            `json:"dependency_wait"`
	FirstPass      string            `json:"first_pass_acceptance"`
	Usage          analyticsUsage    `json:"usage"`
}

type analyticsUsage struct {
	Tokens       string `json:"tokens"`
	CachedTokens string `json:"cached_tokens"`
	Cost         string `json:"cost"`
}

type workerAnalytics struct {
	Execution             executionSummary `json:"execution"`
	ReservationToDispatch durationSummary  `json:"reservation_to_dispatch"`
	DispatchToDelivery    durationSummary  `json:"dispatch_to_delivery"`
	ReportToAcceptance    durationSummary  `json:"report_to_acceptance"`
	TurnEndToFollowUp     durationSummary  `json:"turn_end_to_follow_up_reservation"`
	ReviewRoundsUsed      int              `json:"review_rounds_used"`
	FollowUps             int              `json:"follow_ups"`
	Replacements          int              `json:"replacements"`
}

type commandAnalytics struct {
	Execution         executionSummary `json:"execution"`
	StartToFinalized  durationSummary  `json:"start_to_finalized"`
	FinalizedToAccept durationSummary  `json:"finalized_to_acceptance"`
}

// Only producer identifiers are exported. An absent identifier is an unknown
// cohort dimension, including for legacy attempts without producer evidence.
type workerGroup struct {
	Profile string `json:"profile,omitempty"`
	Harness string `json:"harness,omitempty"`
	workerAnalytics
}

type workerUtilization struct {
	RunLimit         int      `json:"run_limit"`
	AvailableSlotMS  *float64 `json:"available_slot_ms"`
	ObservedFraction *float64 `json:"observed_fraction"`
	OutsideWindow    int      `json:"intervals_outside_window"`
}

type durationSummary struct {
	Samples int    `json:"samples"`
	Missing int    `json:"missing"`
	Invalid int    `json:"invalid"`
	SumMS   *int64 `json:"sum_ms"`

	sum time.Duration // Negative when the total exceeds time.Duration.
}

type executionSummary struct {
	durationSummary
	ElapsedBasis string `json:"elapsed_basis"`
	OverlapBasis string `json:"overlap_basis"`
	UnionMS      *int64 `json:"union_ms"`
	Peak         *int   `json:"peak_concurrency"`
}

const (
	workerElapsedBasis  = "estimated_wall_delivery_to_turn_end"
	commandElapsedBasis = "measured_command_elapsed"
)

type interval struct {
	start, end time.Time
}

func (d *durationSummary) addSpan(span interval) bool {
	switch {
	case span.start.IsZero() || span.end.IsZero():
		d.Missing++
	case span.end.Before(span.start):
		d.Invalid++
	default:
		elapsed := span.end.Sub(span.start)
		// Sub saturates at MaxInt64, which is also a valid exact span.
		if elapsed == math.MaxInt64 && span.start.Add(elapsed).Before(span.end) {
			elapsed = -1
		}
		d.add(elapsed)
		return true
	}
	return false
}

func (d *durationSummary) add(elapsed time.Duration) {
	d.Samples++
	if elapsed < 0 || d.sum < 0 || elapsed > math.MaxInt64-d.sum {
		d.sum = -1
		d.SumMS = nil
		return
	}
	d.sum += elapsed
	ms := d.sum.Milliseconds()
	d.SumMS = &ms
}

type executionIntervals struct {
	durationSummary
	spans []interval
}

func (e *executionIntervals) addInterval(span interval) {
	if e.addSpan(span) {
		e.spans = append(e.spans, span)
	}
}

func (e *executionIntervals) summarize(basis string) executionSummary {
	result := executionSummary{
		durationSummary: e.durationSummary,
		ElapsedBasis:    basis, OverlapBasis: "estimated_utc_wall_half_open_intervals",
	}
	if e.Samples == 0 {
		return result
	}
	type edge struct {
		at    time.Time
		delta int
	}
	edges := make([]edge, 0, 2*len(e.spans))
	for _, span := range e.spans {
		if span.start.Before(span.end) {
			edges = append(edges, edge{span.start, 1}, edge{span.end, -1})
		}
	}
	slices.SortFunc(edges, func(a, b edge) int {
		// End an interval before starting another at the same instant.
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.delta, b.delta))
	})
	var union durationSummary
	union.add(0)
	var previous time.Time
	active, peak := 0, 0
	for _, edge := range edges {
		if active > 0 {
			union.addSpan(interval{previous, edge.at})
		}
		active += edge.delta
		peak = max(peak, active)
		previous = edge.at
	}
	result.UnionMS, result.Peak = union.SumMS, &peak
	return result
}

type workerMeasurements struct {
	workerAnalytics
	execution executionIntervals
}

type producerGroup struct{ profile, harness string }

var producerIdentifier = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

func workerProducer(p AttemptProducer, fallbackHarness string) producerGroup {
	var group producerGroup
	if producerIdentifier.MatchString(p.Profile) {
		group.profile = p.Profile
	}
	if p.Harness == "" {
		p.Harness = fallbackHarness
	}
	if producerIdentifier.MatchString(p.Harness) {
		group.harness = p.Harness
	}
	return group
}

// Turn end is a saved observation, or the first receipt for this attempt when
// no terminal completion was saved. A terminal error or ended turn can inform
// the follow-up gap without counting as a completed worker execution window.
func workerTurnEnd(t AttemptTiming) time.Time {
	if !t.Completion.At.IsZero() {
		return t.Completion.At
	}
	return t.ResponseAt
}

func (w *workerMeasurements) add(t, previous AttemptTiming, followUp, replacement, reviewRound bool) {
	end := workerTurnEnd(t)
	span := interval{t.Delivered.At, end}
	// Receipt-proven delivery establishes submission, but cannot date it.
	if t.Delivered.Source == "response" || (!t.Completion.At.IsZero() && t.Completion.Turn != "finished") {
		span.end = time.Time{}
	}
	w.execution.addInterval(span)
	w.ReservationToDispatch.addSpan(interval{t.ReservedAt, t.DispatchAt})
	delivery := t.Delivered.At
	if t.Delivered.Source == "response" {
		delivery = time.Time{}
	}
	w.DispatchToDelivery.addSpan(interval{t.DispatchAt, delivery})
	w.ReportToAcceptance.addSpan(interval{t.ReportedAt, t.AcceptedAt})
	if followUp {
		w.FollowUps++
		w.TurnEndToFollowUp.addSpan(interval{workerTurnEnd(previous), t.ReservedAt})
	}
	if replacement {
		w.Replacements++
	}
	if reviewRound {
		w.ReviewRoundsUsed++
	}
}

func (w *workerMeasurements) addMissing(attempts, followUps, replacements, rounds int) {
	w.execution.Missing += attempts
	w.ReservationToDispatch.Missing += attempts
	w.DispatchToDelivery.Missing += attempts
	w.ReportToAcceptance.Missing += attempts
	w.TurnEndToFollowUp.Missing += followUps
	w.FollowUps += followUps
	w.Replacements += replacements
	w.ReviewRoundsUsed += rounds
}

func recordWorker(task *Task, workers *workerMeasurements, groupFor func(producerGroup) *workerMeasurements) {
	// Legacy ledgers can omit attempts. Handle the current attempt separately
	// for terminal attribution and count missing historical attempts in bulk.
	current := max(1, task.Attempt)
	attempts := current
	followUps := attempts - 1
	roundsUsed := max(0, task.roundsUsed())
	rounds := roundsUsed
	replacements := 0
	if task.Replaces != "" {
		replacements = 1
	}
	recordAttempt := func(number int, record AttemptRecord, fallbackHarness string) {
		timing := record.Evidence.Timing
		previous := task.Attempts[number-1].Evidence.Timing
		followUp, replacement, reviewRound := number > 1, number == 1 && task.Replaces != "", number <= roundsUsed
		workers.add(timing, previous, followUp, replacement, reviewRound)
		groupFor(workerProducer(record.Evidence.Producer, fallbackHarness)).add(timing, previous, followUp, replacement, reviewRound)
		attempts--
		if followUp {
			followUps--
		}
		if replacement {
			replacements--
		}
		if reviewRound {
			rounds--
		}
	}
	configuredHarness := task.ConfiguredHarness()
	currentRecord := task.Attempts[current]
	currentHarness := configuredHarness
	if currentRecord.Evidence.Producer.Harness == "" {
		// The saved terminal only identifies the current attempt, as in result.
		var terminal struct{ ID, Harness string }
		if json.Unmarshal(task.Terminal, &terminal) == nil && terminal.ID != "" && terminal.Harness != "" {
			currentHarness = terminal.Harness
		}
	}
	recordAttempt(current, currentRecord, currentHarness)
	for number, record := range task.Attempts {
		if number >= 1 && number < current {
			recordAttempt(number, record, configuredHarness)
		}
	}
	if attempts > 0 {
		workers.addMissing(attempts, followUps, replacements, rounds)
		groupFor(workerProducer(AttemptProducer{}, configuredHarness)).addMissing(attempts, followUps, replacements, rounds)
	}
}

func recordCommand(c *CommandEvidence, timing AttemptTiming, execution *executionIntervals, result *commandAnalytics) {
	start, final := c.StartedAt, c.Execution.FinishedAt
	result.StartToFinalized.addSpan(interval{start, final})
	result.FinalizedToAccept.addSpan(interval{final, timing.AcceptedAt})
	elapsed := c.Execution.ElapsedMS
	switch {
	case start.IsZero() || elapsed == nil:
		execution.Missing++
	case *elapsed < 0 || *elapsed > int64((1<<63-1)/time.Millisecond):
		execution.Invalid++
	default:
		// FinishedAt includes finalization. Project the monotonic duration
		// onto UTC for overlap and retain finalization as its own wall span.
		execution.addInterval(interval{start, start.Add(time.Duration(*elapsed) * time.Millisecond)})
	}
}

func utilization(window interval, wall durationSummary, limit int, execution executionIntervals) workerUtilization {
	result := workerUtilization{RunLimit: limit}
	for _, span := range execution.spans {
		if wall.Samples == 1 && (span.start.Before(window.start) || span.end.After(window.end)) {
			result.OutsideWindow++
		}
	}
	if wall.sum > 0 && limit > 0 {
		available := float64(wall.sum) * float64(limit)
		ms := available / float64(time.Millisecond)
		result.AvailableSlotMS = &ms
		if execution.SumMS != nil && result.OutsideWindow == 0 {
			fraction := float64(execution.sum) / available
			result.ObservedFraction = &fraction
		}
	}
	return result
}

// Analytics summarizes one committed ledger snapshot. Load supplies the same
// atomic snapshot as result, without reconciling tasks or reading artifacts.
func (r *Run) Analytics() analytics {
	result := analytics{
		SchemaVersion: 1, Run: r.ID, Groups: []workerGroup{},
		DependencyWait: "unavailable", FirstPass: "unavailable",
		Usage: analyticsUsage{Tokens: "unavailable", CachedTokens: "unavailable", Cost: "unavailable"},
	}
	window := interval{r.CreatedAt, r.UpdatedAt}
	result.LedgerWall.addSpan(window)
	groups := make(map[producerGroup]*workerMeasurements)
	groupFor := func(key producerGroup) *workerMeasurements {
		if groups[key] == nil {
			groups[key] = &workerMeasurements{}
		}
		return groups[key]
	}
	var workers workerMeasurements
	var commands executionIntervals
	for _, task := range r.Tasks {
		if task.Command != nil {
			recordCommand(task.Command, task.Attempts[task.Attempt].Evidence.Timing, &commands, &result.Verification)
		} else {
			recordWorker(task, &workers, groupFor)
		}
	}
	for key, group := range groups {
		group.Execution = group.execution.summarize(workerElapsedBasis)
		result.Groups = append(result.Groups, workerGroup{key.profile, key.harness, group.workerAnalytics})
	}
	slices.SortFunc(result.Groups, func(a, b workerGroup) int {
		return cmp.Or(cmp.Compare(a.Profile, b.Profile), cmp.Compare(a.Harness, b.Harness))
	})
	workers.Execution = workers.execution.summarize(workerElapsedBasis)
	result.Workers = workers.workerAnalytics
	result.Verification.Execution = commands.summarize(commandElapsedBasis)
	result.Utilization = utilization(window, result.LedgerWall, r.Limit, workers.execution)

	combined := executionIntervals{spans: append(workers.execution.spans, commands.spans...)}
	combined.Missing = workers.execution.Missing + commands.Missing
	combined.Invalid = workers.execution.Invalid + commands.Invalid
	for _, span := range combined.spans {
		combined.addSpan(span)
	}
	result.Execution = combined.summarize("worker_estimates_and_measured_command_elapsed")
	return result
}
