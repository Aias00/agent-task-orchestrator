package runtime

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type retryStage struct {
	// Last comparison of distinct review blocker keys. An absent key is not
	// proof that the corresponding requirement has passed.
	ReviewDelta          *ports.ReviewBlockerDelta `json:"review_blockers,omitempty"`
	Category             string                    `json:"category"`
	MaxAttempts          int                       `json:"max_attempts"`
	ExecutionFailures    int                       `json:"execution_failures"`
	MaxExecutionFailures int                       `json:"max_execution_failures"`
	VerificationFailures int                       `json:"verification_failures"`
	ReviewReworks        int                       `json:"review_rework_rounds"`
	MaxReviewRounds      int                       `json:"max_review_rounds"`
	Streak               int                       `json:"no_progress_streak"`
	MaxNoProgress        int                       `json:"max_no_progress"`
	Progress             bool                      `json:"progress_made"`
	RepeatedKind         *string                   `json:"repeated_kind"`
	RepeatedItems        any                       `json:"repeated_items"`
}

type retryTrack struct {
	retryStage
	signature string
	phase     string
	blockers  map[task.StallBlocker]map[[32]byte]struct{}
}

type repeatedBlocker struct {
	File  string `json:"file"`
	Title string `json:"title"`
}

func (s *retryTrack) progress() {
	s.phase, s.signature = "", ""
	s.Streak, s.Progress, s.RepeatedKind, s.RepeatedItems = 0, true, nil, []any{}
}

// Apply after reviewFailure, which initializes the previous blocker set
// and would otherwise overwrite the last execution failure signature.
func (s *retryTrack) restoreRepairFailures(c ports.ReviewContinuation) {
	s.ExecutionFailures = c.RepairFailures
	// The restored findings are a baseline, not a comparison in this run.
	s.Progress = false
	if c.RepairSignature == "" {
		return
	}
	s.phase, s.signature = "execution_failure", c.RepairSignature
	s.Streak = c.RepairStreak
	if s.Streak > 0 {
		s.RepeatedKind = new("execution_failure")
	}
}

func (s *retryTrack) passed(phase string) {
	if s.phase == phase {
		s.progress()
	}
}

func (s *retryTrack) failure(phase, signature string, items any) {
	if signature == "" || phase != s.phase || signature != s.signature {
		s.progress()
		s.phase, s.signature = phase, signature
		return
	}
	s.repeat(phase, items)
}

func (s *retryTrack) repeat(phase string, items any) {
	s.Streak++
	s.Progress, s.RepeatedKind, s.RepeatedItems = false, &phase, items
}

func (s *retryTrack) reviewFailure(findings []ports.Finding) {
	current := make(map[task.StallBlocker]map[[32]byte]struct{})
	for _, f := range findings {
		if f.Severity == "blocker" {
			key := task.ReviewBlockerKey(task.StallBlocker{File: f.File, Category: f.Category, Title: f.Title})
			if current[key] == nil {
				current[key] = make(map[[32]byte]struct{})
			}
			// Compare distinct evidence per key independent of reviewer order. Only
			// the count crosses the runtime boundary, never the evidence or digest.
			if text := strings.TrimSpace(f.Evidence); text != "" {
				current[key][sha256.Sum256([]byte(text))] = struct{}{}
			}
		}
	}
	var remaining []task.StallBlocker
	changed := 0
	for key, prior := range s.blockers {
		if next, ok := current[key]; ok {
			if len(prior) > 0 && len(next) > 0 && !maps.Equal(prior, next) {
				changed++
			}
			remaining = append(remaining, key)
		}
	}
	if s.blockers != nil {
		s.ReviewDelta = &ports.ReviewBlockerDelta{EvidenceChanged: changed, New: len(current) - len(remaining), Repeated: len(remaining), NoLongerReported: len(s.blockers) - len(remaining)}
	}
	if len(remaining) == 0 || len(remaining) != len(s.blockers) {
		s.progress()
	} else {
		slices.SortFunc(remaining, func(a, b task.StallBlocker) int {
			if a.File != b.File {
				return strings.Compare(a.File, b.File)
			}
			if a.Category != b.Category {
				return strings.Compare(a.Category, b.Category)
			}
			return strings.Compare(a.Title, b.Title)
		})
		items := make([]repeatedBlocker, 0, len(remaining))
		for _, key := range remaining {
			items = append(items, repeatedBlocker{File: key.File, Title: key.Title})
		}
		s.repeat("review_blocker", items)
	}
	// Newly reported blockers do not hide a persistent issue. Once one is
	// resolved, the remaining set becomes the baseline for the next round.
	s.blockers = current
	s.phase, s.signature = "review_blocker", ""
}

func (r *execution) repeatedPause(ctx context.Context, feedback *string) (bool, error) {
	m := &r.retry
	if m.Streak == 0 || m.RepeatedKind == nil {
		return false, nil
	}
	items, err := document(m.RepeatedItems)
	if err != nil {
		return true, err
	}
	warning := fmt.Sprintf("Repeated issue (%s, no-progress streak %d/%d): %s. Resolve these issues with a substantive change before retrying.",
		*m.RepeatedKind, m.Streak, m.MaxNoProgress, items)
	*feedback += "\nWARNING: " + warning
	if !m.repeatedLimit() {
		return false, nil
	}
	m.Category = "repeated_no_progress"
	if err = r.event(ctx, "repeated_no_progress", map[string]any{"kind": *m.RepeatedKind, "streak": m.Streak, "items": m.RepeatedItems}); err != nil {
		return true, err
	}
	return true, r.block(ctx, "REPEATED_NO_PROGRESS", bounded(warning, 4000))
}

func (s *retryTrack) repeatedLimit() bool {
	return s.RepeatedKind != nil && task.RepeatedLimitReached(*s.RepeatedKind, s.Streak, s.MaxNoProgress)
}

func stageStep(stage string) string {
	switch stage {
	case "verify":
		return "checks"
	case "review":
		return "reviewer"
	case "host_finalization":
		return "git_commit"
	default:
		return "worker"
	}
}

func (r *execution) stageDocument(state string) (ports.JSONDocument, error) {
	stage := r.retry.retryStage
	// drive seeds reviewFailure before dispatch, including when there are
	// zero repair failures. Settlement must not promote that baseline.
	restored := r.retry.phase == "review_blocker" && stage.ReviewDelta == nil && r.lastReviewDispatch == 0
	if stage.Streak > 0 || r.binding.Attempt == 0 || restored || r.stage == "implement" && state == "running" {
		stage.Progress = false
	}
	if stage.Category == "" {
		stage.Category = r.stage
	}
	step := stageStep(r.stage)
	var activityKey []byte
	if state == "running" && r.stage == "verify" && r.goTestKey != nil {
		activityKey = r.goTestKey.Public().(ed25519.PublicKey)
	}
	var evidence *ports.NoticeEvidence
	if state == "blocked" && r.noticeEvidence.Reason != "" {
		evidence = &r.noticeEvidence
	}
	return document(struct {
		retryStage
		Run       ports.RunID           `json:"run_id"`
		Evidence  *ports.NoticeEvidence `json:"notice_evidence,omitempty"`
		Recovery  *ports.NoticeRecovery `json:"transport_recovery,omitempty"`
		Stage     string                `json:"stage_id"`
		Turn      ports.Attempt         `json:"turn"`
		Attempts  ports.Attempt         `json:"attempts"`
		State     string                `json:"state"`
		Steps     []map[string]any      `json:"steps"`
		Remaining []string              `json:"remaining_stage_ids"`
		Elapsed   float64               `json:"elapsed_seconds"`
		Policy    string                `json:"execution_policy"`
		Deadline  *float64              `json:"execution_deadline"`
		GoTestKey []byte                `json:"go_test_activity_key,omitempty"`
	}{stage, r.binding.RunID, evidence, r.recovery, r.stage, r.binding.Attempt, r.binding.Attempt, state,
		[]map[string]any{{"stage_id": r.stage, "step_id": step, "state": state, "attempts": r.binding.Attempt}},
		[]string{}, time.Since(r.started).Seconds(), ports.ObserverOnly, nil, activityKey})
}
