package runs

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

type analytics struct {
	SchemaVersion  int                 `json:"schema_version"`
	Run            string              `json:"run"`
	LedgerWall     durationSummary     `json:"creation_to_last_update"`
	Execution      executionSummary    `json:"execution"`
	Workers        workerAnalytics     `json:"workers"`
	Verification   commandAnalytics    `json:"verification"`
	Groups         []workerGroup       `json:"groups"`
	Utilization    workerUtilization   `json:"worker_utilization"`
	DependencyWait string              `json:"dependency_wait"`
	FirstPass      FirstPassAcceptance `json:"first_pass_acceptance"`
	Attribution    AttributionSummary  `json:"attribution"`
	Usage          analyticsUsage      `json:"usage"`
}

type analyticsUsage struct {
	Tokens       string `json:"tokens"`
	CachedTokens string `json:"cached_tokens"`
	Cost         string `json:"cost"`
	Status       string `json:"status"`
	Basis        string `json:"basis"`
	Reason       string `json:"reason"`
	Coverage     string `json:"coverage"`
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
		DependencyWait: "unavailable",
		Usage: analyticsUsage{
			Tokens: "unavailable", CachedTokens: "unavailable", Cost: "unavailable",
			Status: "unavailable", Coverage: "none",
		},
	}
	result.FirstPass, result.Attribution = r.analyticsAttribution()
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
	switch {
	case len(groups) > 0:
		result.Usage.Basis, result.Usage.Reason = "unattributed_interactive_session", "interactive_launch_has_no_attributed_usage_receipt"
	case len(r.Tasks) > 0:
		result.Usage.Basis, result.Usage.Reason = "command_unmeasured", "command_usage_not_measured"
	default:
		result.Usage.Basis, result.Usage.Reason = "no_recorded_attempts", "no_recorded_attempts"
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

// FirstPassAcceptance is measured on objectives with a conclusive full review
// of their initial candidate. The remaining in-scope objectives are unknown.
type FirstPassAcceptance struct {
	Status      string   `json:"status"`
	Numerator   int      `json:"numerator"`
	Denominator int      `json:"denominator"`
	Unknown     int      `json:"unknown"`
	Excluded    int      `json:"excluded"`
	Rate        *float64 `json:"rate"`
}

type AttributionSummary struct {
	Candidates           int                          `json:"candidates"`
	InheritedCandidates  int                          `json:"inherited_candidates"`
	Dispositions         map[string]int               `json:"dispositions"`
	Defects              int                          `json:"defects"`
	Retries              map[string]int               `json:"retries"`
	ReviewerLaunches     map[string]int               `json:"reviewer_launches"`
	Exceptions           int                          `json:"exceptions"`
	RemediationAttempts  int                          `json:"remediation_attempts"`
	Replacements         int                          `json:"replacements"`
	Escalations          int                          `json:"escalations"`
	Acceptances          int                          `json:"acceptances"`
	LegacyAcceptances    int                          `json:"legacy_acceptances"`
	PostAcceptanceChecks map[string]int               `json:"post_acceptance_checks"`
	Producers            []AttributionProducerSummary `json:"producers"`
}

type AttributionProducerSummary struct {
	Profile          string `json:"profile,omitempty"`
	Harness          string `json:"harness,omitempty"`
	Category         string `json:"category,omitempty"`
	RouteSource      string `json:"route_source,omitempty"`
	Candidates       int    `json:"candidates"`
	Defects          int    `json:"defects"`
	Dispositions     int    `json:"dispositions"`
	Retries          int    `json:"retries"`
	ReviewerLaunches int    `json:"reviewer_launches"`
}

type escalationAttempt struct {
	key     string // run/task/attempt
	because string
}

type objectiveAttribution struct {
	candidates   map[string]ReviewCandidate
	inherited    map[string]bool
	dispositions []ReviewDisposition
	defects      map[string]ConfirmedDefectRecord
	retries      []InfraRetry
	launches     []ReviewerLaunch
	exceptions   []MaintainerException
	acceptances  []CanonicalAcceptance
	checks       []PostAcceptanceCheck
	remediation  time.Time
	// remediationAttempts, replacements and escalationAttempts are deduplicated
	// across runs by run/task[/attempt] so a successor run never recounts work
	// its originating objective run already counted.
	remediationAttempts map[string]bool
	replacements        map[string]bool
	escalationAttempts  map[string]escalationAttempt
}

func (r *Run) attributionHistory(objectives map[string]*objectiveAttribution) error {
	visit := func(source *Run) {
		if source.Repo != r.Repo {
			return
		}
		for _, task := range source.Tasks {
			h := objectives[task.Objective]
			if h == nil {
				continue
			}
			if task.Replaces != "" {
				if h.replacements == nil {
					h.replacements = make(map[string]bool)
				}
				h.replacements[source.ID+"/"+task.ID] = true
			}
			for number, attempt := range task.Attempts {
				e := attempt.Evidence
				key := fmt.Sprintf("%s/%s/%d", source.ID, task.ID, number)
				switch e.Cause {
				case "remediation", string(ConfirmedDefect):
					if h.remediationAttempts == nil {
						h.remediationAttempts = make(map[string]bool)
					}
					h.remediationAttempts[key] = true
					if task.Reviews == "" && !e.Timing.ReservedAt.IsZero() &&
						(h.remediation.IsZero() || e.Timing.ReservedAt.Before(h.remediation)) {
						h.remediation = e.Timing.ReservedAt
					}
				case "review_escalation":
					if h.escalationAttempts == nil {
						h.escalationAttempts = make(map[string]escalationAttempt)
					}
					h.escalationAttempts[key] = escalationAttempt{key: key, because: e.Because}
				}
			}
		}
		a := source.Attribution
		if a == nil || a.SchemaVersion != 1 {
			return
		}
		for _, item := range a.Candidates {
			if h := objectives[item.Objective]; h != nil {
				if h.candidates == nil {
					h.candidates = make(map[string]ReviewCandidate)
					h.inherited = make(map[string]bool)
				}
				h.candidates[item.ID] = item
				if item.InheritedFrom != "" {
					h.inherited[item.ID] = true
				}
			}
		}
		for _, item := range a.Dispositions {
			if h := objectives[item.Objective]; h != nil {
				h.dispositions = append(h.dispositions, item)
			}
		}
		for _, item := range a.Defects {
			if h := objectives[item.Objective]; h != nil {
				if h.defects == nil {
					h.defects = make(map[string]ConfirmedDefectRecord)
				}
				if previous, ok := h.defects[item.FindingID]; !ok || item.ConfirmedAt.Before(previous.ConfirmedAt) {
					h.defects[item.FindingID] = item
				}
			}
		}
		for _, item := range a.Retries {
			if h := objectives[item.Objective]; h != nil {
				h.retries = append(h.retries, item)
			}
		}
		for _, item := range a.ReviewerLaunches {
			if h := objectives[item.Objective]; h != nil {
				// A receipt may have confirmed delivery since the last worker
				// observation. Use the committed attempt evidence as well.
				if item.Outcome == "unresolved" {
					if task := source.Tasks[item.TaskID]; task != nil &&
						!task.Attempts[item.Attempt].Evidence.Timing.Delivered.At.IsZero() {
						item.Outcome = "started"
					}
				}
				h.launches = append(h.launches, item)
			}
		}
		for _, item := range a.Exceptions {
			if h := objectives[item.Objective]; h != nil {
				h.exceptions = append(h.exceptions, item)
			}
		}
		for _, item := range a.Acceptances {
			if h := objectives[item.Objective]; h != nil {
				h.acceptances = append(h.acceptances, item)
			}
		}
		for _, item := range a.PostAcceptanceChecks {
			if h := objectives[item.Objective]; h != nil {
				h.checks = append(h.checks, item)
			}
		}
	}
	if r.dir == "" {
		visit(r)
		return nil
	}
	return r.eachRun(visit)
}

func eventOrder(a, b AttributionEvent) int {
	aRun, _, _ := strings.Cut(a.ID, "/")
	bRun, _, _ := strings.Cut(b.ID, "/")
	if aRun == bRun {
		return cmp.Compare(a.Order, b.Order)
	}
	return cmp.Or(a.At.Compare(b.At), cmp.Compare(aRun, bRun))
}

func (h *objectiveAttribution) firstPassDecision() string {
	var first, second ReviewCandidate
	for _, c := range h.candidates {
		if !c.Clean || c.ProducerTask == "" || !fullRevision.MatchString(c.Revision) {
			continue
		}
		if first.ID == "" || eventOrder(c.AttributionEvent, first.AttributionEvent) < 0 {
			second, first = first, c
		} else if second.ID == "" || eventOrder(c.AttributionEvent, second.AttributionEvent) < 0 {
			second = c
		}
	}
	if first.ID == "" {
		return ""
	}
	var decision ReviewDisposition
	for _, d := range h.dispositions {
		if d.CandidateID == first.ID && d.ReviewedRevision == first.Revision && d.Scope == "full" &&
			d.Authority == operatorAttested && conclusive(d.Decision) &&
			eventOrder(first.AttributionEvent, d.AttributionEvent) < 0 &&
			(decision.ID == "" || eventOrder(d.AttributionEvent, decision.AttributionEvent) < 0) {
			decision = d
		}
	}
	if decision.ID == "" ||
		(second.ID != "" && eventOrder(second.AttributionEvent, decision.AttributionEvent) < 0) ||
		(!h.remediation.IsZero() && !h.remediation.After(decision.At)) {
		return ""
	}
	return decision.Decision
}

func summarizeAttribution(objectives map[string]*objectiveAttribution) AttributionSummary {
	summary := AttributionSummary{
		Dispositions: make(map[string]int), Retries: make(map[string]int),
		ReviewerLaunches: make(map[string]int), PostAcceptanceChecks: make(map[string]int),
		Producers: []AttributionProducerSummary{},
	}
	type producer struct{ profile, harness, category, source string }
	groups := make(map[producer]*AttributionProducerSummary)
	group := func(profile, harness, category, source string) *AttributionProducerSummary {
		// Only producer identifiers are exported; a hand-crafted snapshot must
		// not leak arbitrary or private paths through any dimension.
		safe := func(value string) string {
			if producerIdentifier.MatchString(value) {
				return value
			}
			return ""
		}
		key := producer{safe(profile), safe(harness), safe(category), safe(source)}
		if groups[key] == nil {
			groups[key] = &AttributionProducerSummary{Profile: key.profile, Harness: key.harness, Category: key.category, RouteSource: key.source}
		}
		return groups[key]
	}
	for _, h := range objectives {
		summary.Candidates += len(h.candidates)
		summary.InheritedCandidates += len(h.inherited)
		summary.Defects += len(h.defects)
		summary.Exceptions += len(h.exceptions)
		summary.Acceptances += len(h.acceptances)
		summary.RemediationAttempts += len(h.remediationAttempts)
		summary.Replacements += len(h.replacements)
		// Escalations count each explicit escalate disposition once, plus each
		// distinct review_escalation attempt not already linked to one: an
		// attempt is linked when its because names the disposition ID or it is
		// the disposition's reviewer task/attempt. Linked attempts never add.
		escalateIDs := make(map[string]bool)
		linkedAttempts := make(map[string]bool)
		for _, disposition := range h.dispositions {
			if disposition.Decision != "escalate" {
				continue
			}
			escalateIDs[disposition.ID] = true
			if disposition.ReviewerTask != "" {
				runID, _, _ := strings.Cut(disposition.ID, "/")
				linkedAttempts[fmt.Sprintf("%s/%s/%d", runID, disposition.ReviewerTask, disposition.ReviewerAttempt)] = true
			}
		}
		summary.Escalations += len(escalateIDs)
		for _, attempt := range h.escalationAttempts {
			if escalateIDs[attempt.because] || linkedAttempts[attempt.key] {
				continue
			}
			summary.Escalations++
		}
		for _, c := range h.candidates {
			group(c.Profile, c.Harness, c.Category, c.RouteSource).Candidates++
		}
		for _, defect := range h.defects {
			c := h.candidates[defect.CandidateID]
			group(defect.OriginProfile, c.Harness, defect.OriginCategory, defect.OriginRouteSource).Defects++
		}
		for _, disposition := range h.dispositions {
			summary.Dispositions[disposition.Decision]++
			var harness string
			for _, launch := range h.launches {
				launchRun, _, _ := strings.Cut(launch.ID, "/")
				dispositionRun, _, _ := strings.Cut(disposition.ID, "/")
				if launchRun == dispositionRun && launch.TaskID == disposition.ReviewerTask && launch.Attempt == disposition.ReviewerAttempt {
					harness = launch.Harness
					break
				}
			}
			group(disposition.ReviewerProfile, harness, disposition.ReviewerCategory, disposition.ReviewerRouteSource).Dispositions++
		}
		for _, retry := range h.retries {
			summary.Retries[retry.Kind]++
			group(retry.Profile, "", retry.Category, retry.RouteSource).Retries++
		}
		for _, launch := range h.launches {
			summary.ReviewerLaunches[launch.Outcome]++
			group(launch.Profile, launch.Harness, launch.Category, launch.RouteSource).ReviewerLaunches++
		}
		for _, accepted := range h.acceptances {
			if accepted.Legacy {
				summary.LegacyAcceptances++
			}
		}
		for _, check := range h.checks {
			summary.PostAcceptanceChecks[check.State]++
		}
	}
	for _, item := range groups {
		summary.Producers = append(summary.Producers, *item)
	}
	slices.SortFunc(summary.Producers, func(a, b AttributionProducerSummary) int {
		return cmp.Or(cmp.Compare(a.Profile, b.Profile), cmp.Compare(a.Harness, b.Harness),
			cmp.Compare(a.Category, b.Category), cmp.Compare(a.RouteSource, b.RouteSource))
	})
	return summary
}

func (r *Run) analyticsAttribution() (FirstPassAcceptance, AttributionSummary) {
	result := FirstPassAcceptance{Status: "unavailable"}
	objectives := make(map[string]*objectiveAttribution)
	for id, task := range r.Tasks {
		if task.Reviews != "" || task.Replaces != "" {
			continue
		}
		objective := task.Objective
		if objective == "" {
			objective = r.ID + "/" + id
		}
		if objective != r.ID+"/"+id {
			continue
		}
		if task.Command != nil || task.NonReview {
			result.Excluded++
			continue
		}
		objectives[objective] = &objectiveAttribution{}
	}
	if len(objectives) == 0 {
		return result, summarizeAttribution(nil)
	}
	if err := r.attributionHistory(objectives); err != nil {
		result.Unknown = len(objectives)
		return result, summarizeAttribution(nil)
	}
	for _, history := range objectives {
		switch history.firstPassDecision() {
		case "accept":
			result.Numerator++
			result.Denominator++
		case "changes_requested":
			result.Denominator++
		default:
			result.Unknown++
		}
	}
	if result.Denominator != 0 {
		rate := float64(result.Numerator) / float64(result.Denominator)
		result.Status, result.Rate = "measured", &rate
	}
	return result, summarizeAttribution(objectives)
}

func (r *Run) ObjectiveAttribution(objective string) (*AttributionSummary, error) {
	h := &objectiveAttribution{}
	objectives := map[string]*objectiveAttribution{objective: h}
	if err := r.attributionHistory(objectives); err != nil {
		return nil, err
	}
	return objectiveAttributionSummary(h), nil
}

func objectiveAttributionSummary(h *objectiveAttribution) *AttributionSummary {
	if len(h.candidates)+len(h.dispositions)+len(h.defects)+len(h.retries)+len(h.launches)+
		len(h.exceptions)+len(h.acceptances)+len(h.checks)+len(h.remediationAttempts)+
		len(h.replacements)+len(h.escalationAttempts) == 0 {
		return nil
	}
	summary := summarizeAttribution(map[string]*objectiveAttribution{"": h})
	return &summary
}
