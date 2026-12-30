package ports

import (
	"context"
	"time"
)

const (
	ActivityMaxChecks   = 32
	ActivityMaxMembers  = 64
	ActivityFreshness   = 30 * time.Second
	ActivityMaxPackages = 4096
)

type GoTestKind string

const (
	GoTestFullRace GoTestKind = "full_race"
	GoTestFocused  GoTestKind = "focused"
)

type GoTestActivity struct {
	Kind           GoTestKind `json:"kind"`
	LastEventAt    *time.Time `json:"last_event_at,omitempty"`
	PackagesPassed *int       `json:"packages_passed,omitempty"`
}

// ActivityBinding is a read witness for a member of a particular checkpoint.
// The execution host and parent authority both validate it independently.
type ActivityBinding struct {
	Parent     TaskID
	Task       TaskID
	Run        RunID
	Generation Generation
	Epoch      Epoch
}

// MemberActivity carries only allowlisted observations from an execution host.
// Worktree is an opaque host identity for comparing checkouts. It is private to
// the reducer and never appears in the public summary.
type MemberActivity struct {
	Binding   ActivityBinding
	At        time.Time
	Stage     string
	StageRun  RunID   `json:",omitempty"`
	Step      string  `json:",omitempty"`
	Attempt   Attempt `json:",omitempty"`
	ChildLive bool
	Scan      string
	Worktree  SHA256
	Checks    []GoTestActivity
}

type ParentActivityReader func(context.Context, ParentSnapshot) []MemberActivity

type MemberActivitySummary struct {
	TaskID         TaskID           `json:"task_id"`
	Run            RunID            `json:"run_id"`
	Generation     Generation       `json:"generation"`
	ObservedAt     time.Time        `json:"observed_at"`
	Stage          string           `json:"stage,omitempty"`
	Step           string           `json:"step,omitempty"`
	Attempt        Attempt          `json:"attempt,omitempty"`
	ChildProcess   string           `json:"child_process"`
	GoTestEvidence string           `json:"go_test_evidence"`
	GoTests        []GoTestActivity `json:"go_tests,omitempty"`
}

type ParentActivitySummary struct {
	Stopped      int                     `json:"stopped,omitempty"`
	ChildCount   int                     `json:"child_count"`
	Passed       int                     `json:"passed"`
	Running      int                     `json:"running"`
	Queued       int                     `json:"queued"`
	Blocked      int                     `json:"blocked"`
	FinalRunning bool                    `json:"final_running"`
	Observed     int                     `json:"observed_members"`
	FullRace     int                     `json:"observed_full_race"`
	Focused      int                     `json:"observed_focused"`
	Duplicate    []TaskID                `json:"duplicate_full_race_members,omitempty"`
	Members      []MemberActivitySummary `json:"members,omitempty"`
}
