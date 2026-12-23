package integrationtests

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

type orchestrationMetrics struct {
	Scenario      string `json:"scenario"`
	Configuration string `json:"configuration"`
	Trials        int    `json:"trials"`
	Successes     int    `json:"successes"`
	WallMS        int64  `json:"wall_ms"`
	Checks        int    `json:"checks"`
	Repeated      int    `json:"repeated_checks"`
	FailedChecks  int    `json:"failed_checks"`
	ReviewerCalls int    `json:"reviewer_calls"`
	HumanActions  int    `json:"human_interventions"`
}

// TestOrchestrationComparison drives real runtime, Git worktrees, local DAG
// ticks and host verification with deterministic worker/reviewer fixtures.
func TestOrchestrationComparison(t *testing.T) {
	requireGitIntegration(t)
	for _, scenario := range []string{"delivery", "repair", "aggregate"} {
		for _, configuration := range []string{"worker", "dag", "reviewer"} {
			t.Run(scenario+"/"+configuration, func(t *testing.T) {
				runOrchestrationComparison(t, scenario, configuration)
			})
		}
	}
}

func runOrchestrationComparison(t *testing.T, scenario, configuration string) {
	m := orchestrationMetrics{Scenario: scenario, Configuration: configuration, Trials: 1}
	seen := make(map[string]bool)
	var mu sync.Mutex
	execCheck := fixtureExec(func(ctx context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		cmd := exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...)
		cmd.Dir, cmd.Env = req.Directory, []string{"PATH=/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		exit := 0
		var status *exec.ExitError
		if errors.As(err, &status) {
			exit, err = status.ExitCode(), nil
		}
		mu.Lock()
		defer mu.Unlock()
		m.Checks++
		if exit != 0 {
			m.FailedChecks++
		}
		key := strings.Join(req.Argv, "\x00")
		if seen[key] {
			m.Repeated++
		}
		seen[key] = true
		return ports.ProcessResult{Code: platform.OK, ExitCode: &exit, Cleanup: ports.ProcessExited, Stdout: out}, err
	})
	names := []string{"a"}
	if scenario == "aggregate" {
		names = append(names, "b")
	}
	check := func(files []string) []string {
		var predicates []string
		for _, name := range files {
			predicates = append(predicates, "test \"$(cat "+name+".txt 2>/dev/null)\" = ready")
		}
		return []string{"/bin/sh", "-c", strings.Join(predicates, " && ")}
	}
	write := func(req ports.WorkerRequest, files []string) (ports.WorkerResult, error) {
		data := "ready"
		if scenario == "repair" && req.Dispatch.Run.Attempt == 1 {
			data = "incomplete"
		}
		for _, name := range files {
			if err := os.WriteFile(filepath.Join(req.Worktree, name+".txt"), []byte(data), 0600); err != nil {
				return ports.WorkerResult{}, err
			}
		}
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}, nil
	}
	var started time.Time
	var fixture *localFixture
	var observedTasks []ports.TaskID
	if configuration == "dag" {
		var nodes []workflowNode
		for _, name := range names {
			nodes = append(nodes, workflowNode{name: name})
		}
		g := newGitWorkflowFixtureWithChecks(t, nodes, false, func(name string) []string {
			if name == "integrate" {
				return check(names)
			}
			return check([]string{name})
		})
		fixtureExecutorFields(g.executor).Workers[ports.ProviderCodex] = workflowFixtureWorker(func(_ context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
			return write(req, []string{req.Dispatch.Run.Task.ChildName})
		})
		checks := g.executor.Checks.(verification.Checks)
		checks.Exec = execCheck
		*fixtureExecutorFields(g.executor).Checks = checks
		started = time.Now()
		g.tick(t)
		var runs []ports.RunPreparation
		for _, name := range names {
			runs = append(runs, g.launch(t, name))
		}
		results := make(chan error, len(runs))
		for _, run := range runs {
			go func() { results <- g.executor.Execute(g.ctx, run) }()
		}
		for range runs {
			must(t, <-results)
		}
		g.tick(t)
		g.finish(t, parent.Final)
		parent := g.tick(t)
		if parent.Status == "completed" {
			m.Successes = 1
		}
		fixture = g.localFixture
		for _, child := range parent.Children {
			observedTasks = append(observedTasks, child.Task.ID)
		}
		observedTasks = append(observedTasks, parent.Final.Task.ID)
	} else {
		var reviewer map[string]any
		if configuration == "reviewer" {
			reviewer = map[string]any{"agent": map[string]any{"kind": "claude"}, "max_review_rounds": 2}
		}
		r := newReviewRegression(t, reviewer, nil, func(w map[string]any) {
			w["acceptance"].([]map[string]any)[0]["checks"] = [][]string{check(names)}
		})
		fixtureExecutorFields(r.engine).Workers[ports.ProviderCodex] = workflowFixtureWorker(func(_ context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
			return write(req, names)
		})
		r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
			m.ReviewerCalls++
			return regressionVerdict("approve")
		}
		checks := r.engine.Checks.(verification.Checks)
		checks.Exec = execCheck
		*fixtureExecutorFields(r.engine).Checks = checks
		started = time.Now()
		must(t, r.engine.Execute(r.ctx, r.prep))
		row, err := r.store.Task(r.ctx, taskOne)
		must(t, err)
		if row.Summary.State == "completed" {
			m.Successes = 1
		}
		fixture, observedTasks = r.localFixture, []ports.TaskID{taskOne}
	}
	m.WallMS = time.Since(started).Milliseconds()
	for _, id := range observedTasks {
		var cursor ports.EventID
		events, err := fixture.store.Events(fixture.ctx, id, &cursor, 200)
		must(t, err)
		if len(events) == 200 {
			t.Fatal("benchmark intervention log exceeded a page")
		}
		for _, event := range events {
			switch event.Kind {
			case "question_answered", "acceptance_recorded", "task_input_stored", "runtime_reconciliation", "task_resumed", "stop_requested":
				m.HumanActions++
			}
		}
	}
	wantFailures, wantReviews := 0, 0
	if scenario == "repair" {
		wantFailures = 1
	}
	if configuration == "reviewer" {
		wantReviews = 1
	}
	raw, err := json.Marshal(m)
	must(t, err)
	t.Logf("ATO_COMPARISON %s", raw)
	if m.Successes != 1 || m.FailedChecks != wantFailures || m.ReviewerCalls != wantReviews || m.HumanActions != 0 {
		t.Fatalf("unexpected outcome: %s", raw)
	}
}
