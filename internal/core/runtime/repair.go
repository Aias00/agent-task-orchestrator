package runtime

import (
	"bytes"
	"context"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// This gate runs only for candidates that would otherwise enter verification.
// Never turn a request for input or a genuine worker blocker into an auto-retry.
func (r *execution) checkRepair(ctx context.Context, s *executionStages, w ports.WorkerResult) (stageOutcome, error) {
	items := r.priorReview.items
	if len(items) == 0 {
		return stageContinue, nil
	}
	root, err := os.OpenRoot(r.wt.Path)
	if err != nil {
		return stageFinished, err
	}
	defer root.Close()
	lines := make(map[string]int)
	checks, problem := contract.RepairCoverage(items, w.RepairChecks, func(c ports.WorkerRepairCheck) bool {
		if r.engine.Redact == nil || r.engine.Redact(c.Observation) != c.Observation || r.engine.Redact(c.Path) != c.Path {
			return false
		}
		if _, ok := lines[c.Path]; !ok {
			lines[c.Path] = evidenceLines(ctx, root, c.Path)
		}
		last, err := strconv.Atoi(c.Lines[strings.LastIndexByte(c.Lines, 'L')+1:])
		return err == nil && last > 0 && last <= lines[c.Path]
	})
	receipt := map[string]any{
		"attempt": r.binding.Attempt, "dispatch_id": r.workerDispatch.ID, "previous_product_id": r.priorReview.product,
		"expected": len(items), "reported": len(checks), "complete": problem == "", "repair_checks": checks,
	}
	if problem != "" {
		receipt["reason"] = bounded(problem, 2000)
		return r.retryWorkerFailure(ctx, s, "Incomplete repair evidence. Fix remaining obligations and return all repair_checks for the current worktree.", bounded(problem, 2000), receipt)
	}
	if err := r.event(ctx, "worker_repair_coverage", receipt); err != nil {
		return stageFinished, err
	}
	r.priorReview.checks = checks
	return stageContinue, nil
}

// Evidence comes from the candidate worktree. Count the final unterminated
// line too. Do not follow links outside the root or read devices and pipes.
func evidenceLines(ctx context.Context, root *os.Root, path string) int {
	info, err := root.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	file, err := root.Open(path)
	if err != nil {
		return 0
	}
	defer file.Close()
	var buf [32 * 1024]byte
	var lines int
	var last byte
	for ctx.Err() == nil {
		n, err := file.Read(buf[:])
		if n > 0 {
			lines += bytes.Count(buf[:n], []byte{'\n'})
			last = buf[n-1]
		}
		if err == io.EOF {
			if info.Size() > 0 && last != '\n' {
				lines++
			}
			return lines
		}
		if err != nil {
			break
		}
	}
	return 0
}
