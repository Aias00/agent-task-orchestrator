package gitops

import (
	"context"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const maxFactWorktrees = 32

// WorktreeFacts is a bounded observation of Git metadata. It carries no
// absolute paths, file names, diffs, remote URLs or Git diagnostic output.
type WorktreeFacts struct {
	Repo         ports.RepoAlias `json:"repo"`
	ObservedAt   time.Time       `json:"observed_at"`
	Reference    string          `json:"reference,omitempty"`
	ReferenceOID string          `json:"reference_oid,omitempty"`
	Truncated    bool            `json:"truncated"`
	Worktrees    []WorktreeFact  `json:"worktrees"`
}

type WorktreeFact struct {
	Name        string `json:"name"`
	Branch      string `json:"branch,omitempty"`
	Head        string `json:"head,omitempty"`
	Main        bool   `json:"main"`
	Detached    bool   `json:"detached"`
	Locked      bool   `json:"locked"`
	StorageLock bool   `json:"ato_storage_lock,omitempty"`
	Prunable    bool   `json:"prunable"`
	Bare        bool   `json:"bare"`
	Managed     bool   `json:"ato_branch"`
	GitStatus   string `json:"git_status"`
	Ancestry    string `json:"ancestry"`
	ATOState    string `json:"ato_task_state,omitempty"`
	ATOLedger   string `json:"ato_cleanup_ledger,omitempty"`
	lockReason  string
}

// ManagedWorktreeState receives a Git-listed checkout path for ledger binding.
// The path never enters the report.
type ManagedWorktreeState func(context.Context, string, string) (state, cleanup string)

func (r *Repository) InspectWorktrees(ctx context.Context, repo ports.Repository, managed ManagedWorktreeState) (WorktreeFacts, error) {
	report := WorktreeFacts{Repo: repo.Alias, ObservedAt: time.Now().UTC(), Worktrees: []WorktreeFact{}}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := verifyRoot(ctx, repo.Root, repo.Key); err != nil {
		return report, err
	}
	raw, _, err := gitLimit(ctx, repo.Root, nil, nil, 256<<10, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return report, failure(ports.ErrInvalidEvidence, "Git worktree list is unavailable within the observation limit")
	}
	report.Reference = "refs/remotes/origin/HEAD"
	report.ReferenceOID = factCommit(ctx, repo.Root, report.Reference)
	if report.ReferenceOID == "" {
		report.Reference = "registered checkout HEAD"
		report.ReferenceOID = factCommit(ctx, repo.Root, "HEAD")
	}
	if report.ReferenceOID == "" {
		report.Reference = ""
	}
	for record := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\x00"), "\x00\x00") {
		if record == "" {
			continue
		}
		if len(report.Worktrees) == maxFactWorktrees || ctx.Err() != nil {
			report.Truncated = true
			break
		}
		fact, path := parseWorktreeFact(record)
		if path == "" {
			return report, failure(ports.ErrInvalidEvidence, "Git worktree record is invalid")
		}
		fact.Main = len(report.Worktrees) == 0
		if fact.Managed {
			fact.ATOLedger = "unknown"
			if managed != nil && strings.HasPrefix(fact.Branch, "ato/task-") {
				fact.ATOState, fact.ATOLedger = managed(ctx, path, fact.Branch)
			}
			if fact.Locked {
				id := ports.TaskID(strings.TrimPrefix(fact.Branch, "ato/"))
				wt := ports.Worktree{Task: ports.TaskBinding{ID: id, Repository: repo}, Path: path}
				fact.StorageLock = r.matchesStorageLock(wt, fact.lockReason)
			}
		}
		fact.lockReason = ""
		report.Worktrees = append(report.Worktrees, observeWorktree(ctx, repo, report.ReferenceOID, path, fact))
	}
	return report, nil
}

func parseWorktreeFact(record string) (WorktreeFact, string) {
	fact := WorktreeFact{GitStatus: "unknown", Ancestry: "unknown"}
	var path string
	for field := range strings.SplitSeq(record, "\x00") {
		key, value, _ := strings.Cut(field, " ")
		switch key {
		case "worktree":
			path = value
			name := filepath.Base(path)
			fact.Name = factLabel(name)
			fact.Managed = fact.Managed || taskPattern.MatchString(name)
		case "HEAD":
			if oidPattern.MatchString(value) {
				fact.Head = value
			}
		case "branch":
			fact.Branch = factLabel(strings.TrimPrefix(value, "refs/heads/"))
			fact.Managed = fact.Managed || strings.HasPrefix(value, "refs/heads/ato/task-")
		case "locked":
			fact.Locked = true
			fact.lockReason = value
		case "prunable":
			fact.Prunable = true
		case "bare":
			fact.Bare = true
		case "detached":
			fact.Detached = true
		}
	}
	return fact, path
}

func factLabel(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return '?'
		}
		return r
	}, value)
	runes := []rune(value)
	return string(runes[:min(len(runes), 120)])
}

func factCommit(ctx context.Context, root, ref string) string {
	raw, _, err := gitLimit(ctx, root, nil, nil, 128, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	oid := strings.TrimSpace(string(raw))
	if err != nil || !oidPattern.MatchString(oid) {
		return ""
	}
	return oid
}

func observeWorktree(ctx context.Context, repo ports.Repository, ref, path string, fact WorktreeFact) WorktreeFact {
	if ref != "" && fact.Head != "" {
		_, code, _ := gitLimit(ctx, repo.Root, nil, nil, 1024, "merge-base", "--is-ancestor", fact.Head, ref)
		switch code {
		case 0:
			fact.Ancestry = "reachable"
		case 1:
			fact.Ancestry = "not_reachable"
		}
	}
	if fact.Bare || fact.Prunable || fact.Head == "" || verifyRoot(ctx, path, repo.Key) != nil ||
		factCommit(ctx, path, "HEAD") != fact.Head {
		return fact
	}

	// Use the existing filter suppression and disable submodule traversal.
	// An otherwise clean index with any submodule needs a separate inspection.
	env, err := checkoutEnv(ctx, path)
	if err != nil {
		return fact
	}
	raw, _, err := gitLimit(ctx, path, env, nil, 64<<10, "status", "--porcelain=v1", "-z",
		"--untracked-files=normal", "--ignore-submodules=dirty", "--no-renames")
	if err != nil || factCommit(ctx, path, "HEAD") != fact.Head {
		return fact
	}
	if len(raw) > 0 {
		fact.GitStatus = "dirty"
		return fact
	}
	index, _, err := gitLimit(ctx, path, env, nil, 512<<10, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return fact
	}
	for entry := range strings.SplitSeq(string(index), "\x00") {
		if entry == "" {
			continue
		}
		if len(entry) < 8 || entry[0] == 'S' || (entry[0] >= 'a' && entry[0] <= 'z') || entry[2:8] == "160000" {
			return fact
		}
	}
	fact.GitStatus = "clean"
	return fact
}
