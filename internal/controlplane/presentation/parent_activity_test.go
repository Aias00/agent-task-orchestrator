package presentation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestParentActivitySummary(t *testing.T) {
	now := time.Now().UTC()
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent", Kind: ports.ParentTask}, Status: "running", Epoch: 5}
	for _, tc := range []struct{ id, state string }{
		{"one", "running"}, {"two", "running"}, {"remote", "running"}, {"passed", "passed"}, {"edge", "queued"}, {"blocked", "blocked"},
	} {
		run := ports.RunID("run-" + tc.id)
		p.Children = append(p.Children, ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(tc.id), ParentID: &p.Task.ID},
			Generation: 4, RunID: &run, State: tc.state})
	}
	one, _ := parentactivity.Binding(p, p.Children[0])
	two, _ := parentactivity.Binding(p, p.Children[1])
	remote, _ := parentactivity.Binding(p, p.Children[2])
	old := remote
	old.Generation--
	last, passed := now.Add(-time.Second), 34
	p.Activity = new(ports.ParentActivitySummary)
	*p.Activity = parentactivity.Summary(p, []ports.MemberActivity{
		{Binding: one, At: now, Stage: "implement", ChildLive: true, Scan: "complete", Worktree: contract.SHA256([]byte("/fixture/one")),
			Checks: []ports.GoTestActivity{{Kind: ports.GoTestFullRace}, {Kind: ports.GoTestFullRace, LastEventAt: &last, PackagesPassed: &passed}}},
		{Binding: two, At: now, Stage: "verify", ChildLive: true, Scan: "partial", Worktree: contract.SHA256([]byte("/fixture/two")),
			Checks: []ports.GoTestActivity{{Kind: ports.GoTestFullRace}, {Kind: ports.GoTestFocused}, {Kind: "private command"}}},
		{Binding: old, At: now, Stage: "review"},
		{Binding: remote, At: now.Add(-time.Minute), Stage: "review"},
	}, now)
	got := Overview(p, nil).Activity
	if got.Passed != 1 || got.Running != 3 || got.Queued != 1 || got.Blocked != 1 ||
		got.Observed != 2 || got.FullRace != 3 || got.Focused != 1 || len(got.Duplicate) != 1 || got.Duplicate[0] != "one" {
		t.Fatalf("activity summary %+v", got)
	}
	if latest := parentactivity.LatestTest(*got); latest == nil || *latest.PackagesPassed != 34 ||
		got.Members[0].GoTests[0].PackagesPassed != nil || got.Members[1].GoTestEvidence != "partial" {
		t.Fatalf("event evidence %+v", got.Members)
	}
	for _, view := range []any{Overview(p, nil),
		New().Status(ports.StatusView{Task: ports.TaskSummary{Task: p.Task}, Parent: &p}),
		New().Status(ports.StatusView{Task: ports.TaskSummary{Task: p.Task}, ParentActivity: p.Activity})} {
		raw, err := json.Marshal(view)
		if err != nil || !strings.Contains(string(raw), `"packages_passed":34`) ||
			strings.Contains(string(raw), "private command") || strings.Contains(string(raw), "/fixture/") ||
			strings.Contains(strings.ToLower(string(raw)), "worktree") {
			t.Fatalf("public activity %s, %v", raw, err)
		}
	}
}
