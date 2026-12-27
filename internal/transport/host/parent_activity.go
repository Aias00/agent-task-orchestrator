package host

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
)

type activityTarget struct {
	binding   ports.ActivityBinding
	executor  ports.ProcessIdentity
	child     ports.ProcessIdentity
	worktree  string
	stage     string
	step      string
	attempt   ports.Attempt
	goTestKey [ed25519.PublicKeySize]byte
	hasGoKey  bool
}

type activitySamples struct {
	mu       sync.Mutex
	active   int
	recent   map[activityTarget]activitySample
	inflight map[activityTarget]*activityFlight
}

type activitySample struct {
	at     time.Time
	result *ports.MemberActivity
}

type activityFlight struct {
	done   chan struct{}
	result *ports.MemberActivity
}

func (q *LocalQueries) parentActivity(ctx context.Context, p ports.ParentSnapshot) []ports.MemberActivity {
	if p.Task.Owner != "@local" {
		return nil
	}
	return parentactivity.Collect(ctx, p, func(ctx context.Context, child ports.ChildSnapshot, b ports.ActivityBinding) *ports.MemberActivity {
		return q.memberActivity(ctx, child.Task, b, nil)
	})
}

func (q *LocalQueries) activityTarget(ctx context.Context, expected ports.TaskBinding, b ports.ActivityBinding) (activityTarget, *time.Time, bool) {
	if q.Store == nil {
		return activityTarget{}, nil, false
	}
	row, run, err := q.Store.WatchdogTarget(ctx, b.Task)
	t := row.Summary.Task
	if err != nil || row.Stop || run == nil || run.Stop || run.State != ports.RunRunning || run.StartedAt == nil ||
		run.Executor == nil || run.Binding.Task.ID != b.Task || run.Binding.RunID != b.Run ||
		t.ID != b.Task || t.Kind != expected.Kind || t.ParentID == nil || *t.ParentID != b.Parent ||
		t.ChildName != expected.ChildName || t.Generation == nil || *t.Generation != b.Generation || !repoMatches(t.Repository, expected.Repository) ||
		row.Worktree == nil || row.Worktree.Task.ID != b.Task {
		return activityTarget{}, nil, false
	}
	var stage struct {
		GoTestKey []byte `json:"go_test_activity_key"`
	}
	if len(run.Stage) <= 64<<10 {
		_ = json.Unmarshal(run.Stage, &stage)
	}
	projection := parentactivity.ReadStage(run.Stage, b.Run)
	target := activityTarget{binding: b, executor: *run.Executor, worktree: row.Worktree.Path, stage: projection.ID,
		step: projection.CurrentStep(), attempt: projection.Attempt}
	if len(stage.GoTestKey) == ed25519.PublicKeySize && target.stage == "verify" {
		copy(target.goTestKey[:], stage.GoTestKey)
		target.hasGoKey = true
	}
	if run.Child != nil {
		target.child = *run.Child
	}
	return target, run.StartedAt, true
}

func (q *LocalQueries) memberActivity(ctx context.Context, expected ports.TaskBinding, b ports.ActivityBinding, node *ports.NodeBinding) *ports.MemberActivity {
	if expected.ID != b.Task || expected.ParentID == nil || *expected.ParentID != b.Parent ||
		expected.Generation == nil || *expected.Generation != b.Generation ||
		expected.ControlEpoch == nil || *expected.ControlEpoch != b.Epoch {
		return nil
	}
	first, started, ok := q.activityTarget(ctx, expected, b)
	if !ok {
		return nil
	}
	inspector := platform.Inspector{}
	executor, err := inspector.Inspect(ctx, first.executor)
	if err != nil || executor.Disposition != ports.ProcessLive {
		return nil
	}
	childLive := false
	if first.child.PID > 1 {
		child, err := inspector.Inspect(ctx, first.child)
		childLive = err == nil && child.Disposition == ports.ProcessLive && child.GroupID != nil && *child.GroupID == first.child.PID
	}
	if !childLive {
		// The run owner may still be between dispatches. Its ledger stage is
		// useful independently of whether the child is observable.
		last, _, ok := q.activityTarget(ctx, expected, b)
		if !ok || first != last {
			return nil
		}
		sample := memberStageSample(first)
		sample.At = time.Now().UTC()
		return sample
	}
	return q.activities.sample(ctx, first, func() *ports.MemberActivity {
		s := memberStageSample(first)
		s.ChildLive = true
		scan, stop := context.WithTimeout(ctx, 500*time.Millisecond)
		dir, goTests, complete := inspector.ObserveGoTests(scan, first.child, first.worktree)
		stop()
		if dir != "" {
			// The same path on two nodes has no bearing on duplicate work.
			identity, err := contract.Digest([]any{node, dir})
			if err == nil {
				s.Worktree, s.Scan = identity, "partial"
				if complete {
					s.Scan = "complete"
				}
			}
		}
		var event *ports.GoTestActivity
		if first.hasGoKey {
			event = runtime.ReadGoTestActivity(q.Runtime, b, first.child, ed25519.PublicKey(first.goTestKey[:]))
		}
		for _, test := range goTests {
			check := ports.GoTestActivity{Kind: test.Kind}
			if event != nil && test.Identity == first.child &&
				event.LastEventAt != nil && !event.LastEventAt.Before(*started) {
				check.LastEventAt, check.PackagesPassed = event.LastEventAt, event.PackagesPassed
			}
			s.Checks = append(s.Checks, check)
		}
		last, _, ok := q.activityTarget(ctx, expected, b)
		owner, err := inspector.Inspect(ctx, first.executor)
		if !ok || first != last || err != nil || owner.Disposition != ports.ProcessLive {
			return nil
		}
		s.At = time.Now().UTC()
		return s
	})
}

func memberStageSample(target activityTarget) *ports.MemberActivity {
	sample := &ports.MemberActivity{Binding: target.binding, Stage: target.stage, Step: target.step, Attempt: target.attempt}
	if target.stage != "" {
		sample.StageRun = target.binding.Run
	}
	return sample
}

func (s *activitySamples) sample(ctx context.Context, target activityTarget, collect func() *ports.MemberActivity) *ports.MemberActivity {
	const interval = 3 * time.Second
	s.mu.Lock()
	now := time.Now()
	if recent, ok := s.recent[target]; ok && now.Sub(recent.at) < interval {
		s.mu.Unlock()
		return recent.result
	}
	if flight := s.inflight[target]; flight != nil {
		s.mu.Unlock()
		select {
		case <-flight.done:
			return flight.result
		case <-ctx.Done():
			return nil
		}
	}
	for key, recent := range s.recent {
		if now.Sub(recent.at) >= interval {
			delete(s.recent, key)
		}
	}
	if s.active >= 8 || len(s.recent)+s.active >= 128 {
		s.mu.Unlock()
		return nil
	}
	if s.inflight == nil {
		s.inflight = make(map[activityTarget]*activityFlight)
	}
	flight := &activityFlight{done: make(chan struct{})}
	s.inflight[target] = flight
	s.active++
	s.mu.Unlock()

	completed := false
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.active--
		delete(s.inflight, target)
		if completed {
			if s.recent == nil {
				s.recent = make(map[activityTarget]activitySample)
			}
			s.recent[target] = activitySample{at: time.Now(), result: flight.result}
		}
		close(flight.done)
	}()
	flight.result = collect()
	completed = true
	return flight.result
}
