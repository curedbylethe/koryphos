package main

import (
	"errors"
	"flag"
	"fmt"

	"github.com/curedbylethe/koryphos/internal/runs"
)

func bindAttemptAttribution(set *flag.FlagSet, options *runs.AttemptAttribution) {
	set.StringVar(&options.Scope, "review-scope", "", "review scope (full or targeted)")
	set.StringVar(&options.Candidate, "candidate", "", "review candidate ID or full Git SHA")
	set.StringVar(&options.Cause, "cause", "", "routing outcome or attribution cause")
	set.StringVar(&options.Because, "because", "", "evidence reference for the cause")
}

func attributionCause(cause string) bool {
	return cause == "remediation" || cause == "infra_retry"
}

func validateAttemptAttribution(set *flag.FlagSet, options runs.AttemptAttribution, reviewer, followUp bool) error {
	var err error
	set.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "review-scope":
			if !reviewer || (options.Scope != "full" && options.Scope != "targeted") {
				err = errors.New("-review-scope requires a reviewer task and full or targeted scope")
			}
		case "candidate":
			if !reviewer || options.Candidate == "" {
				err = errors.New("-candidate requires a reviewer task and a candidate ID or SHA")
			}
		}
	})
	if err != nil {
		return err
	}
	if attributionCause(options.Cause) || followUp && options.Cause != "" {
		if !routeEvidenceID.MatchString(options.Because) {
			return errors.New("-cause requires -because with a recorded evidence reference")
		}
		if options.Cause == "review_escalation" && !reviewer {
			return errors.New("review escalation requires -reviews")
		}
	}
	if followUp {
		switch options.Cause {
		case "", "remediation", "infra_retry", "review_escalation":
		default:
			return errors.New("unknown follow-up cause")
		}
		if options.Cause == "" && options.Because != "" {
			return errors.New("-because requires -cause")
		}
	}
	return nil
}

func reviewDisposition(runID, taskID string, args []string) (*runs.Task, error) {
	set := flags("worker review")
	request := runs.DispositionRequest{}
	set.StringVar(&request.Revision, "revision", "", "reviewed Git revision")
	set.StringVar(&request.Decision, "decision", "accept", "accept, changes-requested, inconclusive, escalate, or exception")
	set.StringVar(&request.Reviewer, "reviewer", "", "reviewer task")
	set.StringVar(&request.Scope, "scope", "", "review scope (full or targeted)")
	set.StringVar(&request.Reason, "reason", "", "reason for the disposition")
	set.StringVar(&request.Rule, "rule", "", "rule covered by an exception")
	set.StringVar(&request.OperationID, "op-id", "", "idempotency key")
	set.Func("finding", "confirmed finding ID (repeatable)", func(value string) error {
		request.FindingIDs = append(request.FindingIDs, value)
		return nil
	})
	if err := parse(set, args); err != nil {
		return nil, err
	}
	if request.Revision == "" {
		return nil, errors.New("-revision is required")
	}
	var err error
	set.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "decision":
			request.ExplicitAccept = request.Decision == "accept"
		case "scope", "reviewer", "op-id":
			if f.Value.String() == "" {
				err = fmt.Errorf("-%s requires a value", f.Name)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	switch request.Decision {
	case "changes-requested":
		request.Decision = "changes_requested"
	case "accept", "inconclusive", "escalate", "exception":
	default:
		return nil, errors.New("invalid -decision")
	}
	// Keep the legacy preflight for the original SHA-only invocation. An
	// operation replay must be resolvable even if the checkout no longer exists.
	if set.NFlag() == 1 {
		if _, err := refreshGit(runID); err != nil {
			return nil, err
		}
	}
	run, err := runs.UpdateWithStateLock(runID, func(run *runs.Run) error {
		return run.RecordDisposition(taskID, request)
	})
	if err != nil {
		return nil, err
	}
	return run.Tasks[taskID], nil
}

func preDeliveryStartupFailure(record terminalRecord, entry runs.AttemptRecord) bool {
	return record.Status == "exited" && !record.DeliveryUncertain && (record.Dispatch == stopped || record.Dispatch == pending) &&
		entry.Evidence.Timing.Delivered.At.IsZero() && entry.Response == nil
}

func observeDispatchAttribution(run *runs.Run, task *runs.Task, before terminalRecord) bool {
	after, err := recordedTerminal(task)
	if err != nil {
		return false
	}
	entry := task.Attempts[task.Attempt]
	changed := false
	if before.Dispatch == sending && after.Dispatch == pending && !entry.Evidence.SubmissionRefused {
		entry.Evidence.SubmissionRefused = true
		task.SaveAttempt(task.Attempt, entry)
		changed = true
	}
	// A refused submission confirmed by either transport or a response receipt
	// is one resend retry per attempt; never record it twice.
	if before.Dispatch == sending && after.Dispatch == submitted && entry.Evidence.SubmissionRefused &&
		(entry.Evidence.Timing.Delivered.Source == "transport" || entry.Evidence.Timing.Delivered.Source == "response") {
		trigger := fmt.Sprintf("%s/%s/%d", run.ID, task.ID, task.Attempt)
		recorded := false
		if run.Attribution != nil {
			for _, retry := range run.Attribution.Retries {
				if retry.Kind == "resend" && retry.TaskID == task.ID && retry.Attempt == task.Attempt {
					recorded = true
					break
				}
			}
		}
		if !recorded {
			run.RecordInfraRetry(task, "resend", trigger)
			changed = true
		}
	}
	return run.ObserveReviewerLaunch(task, preDeliveryStartupFailure(after, entry)) || changed
}
