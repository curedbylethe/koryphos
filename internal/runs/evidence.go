package runs

import (
	"path/filepath"
	"syscall"
	"time"
)

// AttemptEvidence lives in the same snapshot as the attempt's brief and response.
// Its zero value is also valid for attempts written by older versions.
type AttemptEvidence struct {
	CandidateID       string              `json:"candidate_id,omitempty"`
	ReportedRevision  string              `json:"reported_revision,omitempty"`
	ReviewScope       string              `json:"review_scope,omitempty"`
	TargetCandidate   string              `json:"target_candidate,omitempty"`
	Cause             string              `json:"cause,omitempty"`
	Because           string              `json:"because,omitempty"`
	OperationID       string              `json:"operation_id,omitempty"`
	SubmissionRefused bool                `json:"submission_refused,omitempty"`
	Producer          AttemptProducer     `json:"producer,omitzero"`
	ReservedRevision  string              `json:"reserved_revision,omitempty"`
	Timing            AttemptTiming       `json:"timing,omitzero"`
	Outcome           AttemptOutcome      `json:"outcome,omitzero"`
	Blockers          AttemptBlockers     `json:"blockers,omitzero"`
	ReportSource      string              `json:"report_source,omitempty"`
	Usage             *UsageReceipt       `json:"usage,omitempty"`
	Artifacts         []ArtifactReference `json:"artifacts,omitempty"`
}

type AttemptProducer struct {
	Category    string `json:"category,omitempty"`
	RouteSource string `json:"route_source,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Profile     string `json:"profile,omitempty"`
	Harness     string `json:"harness,omitempty"`
}

// These are first recorded observations in UTC. Zero denotes a missing observation.
type AttemptTiming struct {
	ReservedAt time.Time       `json:"reserved_at,omitzero"`
	DispatchAt time.Time       `json:"dispatch_at,omitzero"`
	Delivered  Observation     `json:"delivered,omitzero"`
	Completion TurnObservation `json:"completion,omitzero"`
	ResponseAt time.Time       `json:"response_at,omitzero"`
	ReportedAt time.Time       `json:"reported_at,omitzero"`
	AcceptedAt time.Time       `json:"accepted_at,omitzero"`
}

type Observation struct {
	At     time.Time `json:"at,omitzero"`
	Source string    `json:"source"`
}

type TurnObservation struct {
	Observation
	Turn string `json:"turn"`
}

// AttemptOutcome holds observations as saved. For workers, the current outcome
// comes from the live ledger fields and is archived here on a follow-up.
type AttemptOutcome struct {
	State          string `json:"state,omitempty"`
	StaleFrom      string `json:"stale_from,omitempty"`
	Dispatch       string `json:"dispatch,omitempty"`
	Turn           string `json:"turn,omitempty"`
	Terminal       string `json:"terminal,omitempty"`
	TerminalStatus string `json:"terminal_status,omitempty"`
}

type AttemptBlockers struct {
	Message     string `json:"message,omitempty"`
	StaleReason string `json:"stale_reason,omitempty"`
}

type ArtifactReference struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

// ArtifactAvailable checks a reference without reading the artifact. Like a
// response, an exported artifact must be a private regular file in this run.
func (r *Run) ArtifactAvailable(path string) bool {
	if filepath.Dir(path) != r.dir || filepath.Clean(path) != path {
		return false
	}
	file, err := openPrivate(path, syscall.O_RDONLY)
	if err != nil {
		return false
	}
	file.Close()
	return true
}
