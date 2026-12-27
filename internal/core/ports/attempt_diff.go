package ports

import (
	"context"
	"fmt"
)

type AttemptSelector struct {
	Run     RunID   `json:"run_id"`
	Attempt Attempt `json:"attempt"`
}

type AttemptIdentity struct {
	AttemptSelector
	Task       TaskID      `json:"task_id"`
	Generation *Generation `json:"generation,omitempty"`
}

type AttemptSnapshot struct {
	Base GitOID `json:"base"`
	Tree GitOID `json:"tree"`
	Head GitOID `json:"head"`
	// Product uses the same identity as Products.Snapshot. Tree describes
	// the visible attempt diff and can include an unstaged submodule HEAD.
	Product ProductID `json:"product_id,omitempty"`
}

const (
	AttemptBeforeEvent = "worker_attempt_snapshot_before"
	AttemptAfterEvent  = "worker_attempt_snapshot_after"
)

// AttemptBoundary is anchored to the owner-fenced worker dispatch.
type AttemptBoundary struct {
	AttemptIdentity
	Dispatch EventID          `json:"dispatch_id"`
	Snapshot *AttemptSnapshot `json:"snapshot,omitempty"`
	Artifact SHA256           `json:"artifact_sha256,omitempty"`
	Gap      string           `json:"gap,omitempty"`
}

type AttemptDiff struct {
	AttemptIdentity
	Dispatch       EventID             `json:"dispatch_id"`
	Before         *AttemptSnapshot    `json:"before,omitempty"`
	After          *AttemptSnapshot    `json:"after,omitempty"`
	Artifact       SHA256              `json:"artifact_sha256,omitempty"`
	Gap            string              `json:"gap,omitempty"`
	ReviewCoverage *DiffReviewCoverage `json:"review_coverage,omitempty"`
	// These identify the current product and its verification run, when this
	// diff belongs to the attempt that produced it.
	CurrentProduct ProductID         `json:"current_product_id,omitempty"`
	CurrentRun     RunID             `json:"current_product_run_id,omitempty"`
	Files          []AttemptDiffFile `json:"files,omitempty"`
}

type DiffReviewCoverage struct {
	SnapshotState     string `json:"snapshot_state"`
	TotalFiles        int    `json:"total_files"`
	ReviewableFiles   int    `json:"reviewable_files"`
	UnreviewableFiles int    `json:"unreviewable_files"`
	Truncated         bool   `json:"truncated,omitempty"`
	Gap               string `json:"gap,omitempty"`
	Summary           string `json:"summary"`
}

// Coverage summarizes the retained file metadata independently of patch text.
func (d AttemptDiff) Coverage(truncated bool) DiffReviewCoverage {
	unreviewable := 0
	for _, file := range d.Files {
		if file.Gap != "" || !HasLineChanges(file.Added, file.Deleted) {
			unreviewable++
		}
	}
	return NewDiffReviewCoverage(len(d.Files), unreviewable, truncated, d.Gap)
}

// HasLineChanges reports whether the retained line counts show a text change.
func HasLineChanges(added, deleted *int) bool {
	return added != nil && deleted != nil && (*added > 0 || *deleted > 0)
}

// NewDiffReviewCoverage summarizes snapshot completeness and line reviewability.
func NewDiffReviewCoverage(total, unreviewable int, truncated bool, gap string) DiffReviewCoverage {
	coverage := DiffReviewCoverage{
		TotalFiles: total, ReviewableFiles: total - unreviewable, UnreviewableFiles: unreviewable,
		Truncated: truncated, Gap: gap,
	}
	switch {
	case gap != "":
		coverage.SnapshotState = "gap"
		coverage.Summary = "Capture gap: " + gap
	case total == 0 && !truncated:
		coverage.SnapshotState = "complete_empty"
		coverage.Summary = "Snapshot complete: 0 changed files"
	default:
		coverage.SnapshotState = "complete"
		if truncated || unreviewable > 0 {
			coverage.SnapshotState = "partial"
		}
		files := "files"
		if total == 1 {
			files = "file"
		}
		coverage.Summary = fmt.Sprintf("%d changed %s: %d line-reviewable, %d without reviewable lines",
			total, files, coverage.ReviewableFiles, unreviewable)
		if truncated {
			coverage.Summary += " (truncated)"
		}
	}
	return coverage
}

type AttemptDiffFile struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Added   *int   `json:"added,omitempty"`
	Deleted *int   `json:"deleted,omitempty"`
	Gap     string `json:"line_gap,omitempty"`
	Patch   string `json:"patch,omitempty"`
}

type AttemptList struct {
	Items      []AttemptListItem `json:"items"`
	NextCursor *int64            `json:"next_cursor,omitempty"`
}

type AttemptListItem struct {
	AttemptSelector
	Dispatch EventID `json:"dispatch_id"`
}

type AttemptArtifacts interface {
	AttemptSnapshot(context.Context, Worktree) (AttemptSnapshot, error)
	SaveAttemptDiff(context.Context, Worktree, AttemptDiff) (SHA256, error)
	ReadAttemptDiff(context.Context, AttemptDiff) ([]AttemptDiffFile, error)
}

type AttemptLineComment struct {
	Path string `json:"path"`
	Side string `json:"side"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type AttemptReview struct {
	AttemptSelector
	Artifact SHA256               `json:"artifact_sha256"`
	Comments []AttemptLineComment `json:"comments"`
}
