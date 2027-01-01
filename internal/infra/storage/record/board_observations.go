package record

import (
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func ValidateBoardSamples(samples []ports.BoardObservation) error {
	if len(samples) > ports.BoardObservationBatchSize {
		return Error(ports.ErrInvalidEvidence)
	}
	seen := make(map[ports.TaskID]bool, len(samples))
	for _, sample := range samples {
		if !contract.ValidID(string(sample.TaskID), "task") || seen[sample.TaskID] || sample.RunID == nil ||
			!contract.ValidID(string(*sample.RunID), "run") || sample.Revision < 1 || sample.Cursor < 0 ||
			sample.Generation != nil && *sample.Generation < 0 ||
			sample.ExecutionCount < 1 || sample.WorkerStarts != nil && *sample.WorkerStarts < 0 ||
			len(sample.Questions) > ports.BoardQuestionLimit {
			return Error(ports.ErrInvalidEvidence)
		}
		seen[sample.TaskID] = true
	}
	return nil
}

// Keep worker and diff sample ages relative to the heartbeat while admitting
// freshness on the authority clock. Validate event times on the source
// clock and retain them so heartbeat latency cannot move a transition.
func BoardSamplesOnReceiptClock(samples []ports.BoardObservation, observed, receipt time.Time) []ports.BoardObservation {
	onReceiptClock := func(at *time.Time) *time.Time {
		if at == nil || at.IsZero() {
			return at
		}
		t := receipt.Add(at.Sub(observed)).UTC()
		return &t
	}
	out := slices.Clone(samples)
	for i := range out {
		s := &out[i]
		s.ActiveWorkerAt = onReceiptClock(s.ActiveWorkerAt)
		s.DiffUnavailableAt = onReceiptClock(s.DiffUnavailableAt)
		if stall := s.Stall; stall != nil {
			s.Stall = nil
			if s.RunActive && s.Activity == "quiet" && contract.ValidID(stall.AlertID, "alert") &&
				!stall.ObservedAt.IsZero() && !stall.ObservedAt.After(observed) && !stall.ExpiresAt.Before(observed) &&
				stall.ExpiresAt.Sub(stall.ObservedAt) <= 2*time.Hour {
				s.Stall = &ports.StallObservation{AlertID: stall.AlertID,
					ObservedAt: *onReceiptClock(&stall.ObservedAt), ExpiresAt: *onReceiptClock(&stall.ExpiresAt)}
			}
		}
		if s.StageSince != nil && s.StageSince.After(observed) {
			s.StageSince = nil
		}
		s.Questions = slices.Clone(s.Questions)
		for j := range s.Questions {
			if at := s.Questions[j].OpenedAt; at != nil && at.After(observed) {
				s.Questions[j].OpenedAt = nil
			}
		}
	}
	return out
}
