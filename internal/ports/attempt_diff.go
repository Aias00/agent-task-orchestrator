package ports

import "context"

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
	Base    GitOID    `json:"base"`
	Tree    GitOID    `json:"tree"`
	Head    GitOID    `json:"head"`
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
	Dispatch EventID          `json:"dispatch_id"`
	Before   *AttemptSnapshot `json:"before,omitempty"`
	After    *AttemptSnapshot `json:"after,omitempty"`
	Artifact SHA256           `json:"artifact_sha256,omitempty"`
	Gap      string           `json:"gap,omitempty"`
	// These identify the current product and its verification run, when this
	// diff belongs to the attempt that produced it.
	CurrentProduct ProductID         `json:"current_product_id,omitempty"`
	CurrentRun     RunID             `json:"current_product_run_id,omitempty"`
	Files          []AttemptDiffFile `json:"files,omitempty"`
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
	AttemptSnapshot(context.Context, Worktree, bool) (AttemptSnapshot, error)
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
