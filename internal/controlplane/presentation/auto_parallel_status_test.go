package presentation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

// Exercise the gateway with a synthetic checkpoint and personal action source.
type parallelStatusFixture struct {
	ports.TaskQueries
	checkpoint ports.ParentSnapshot
	hidden     ports.TaskID
	cluster    bool
	gap        ports.ActionItemGap
}

func (f parallelStatusFixture) Status(_ context.Context, _ ports.Caller, r ports.StatusRequest) (ports.StatusView, error) {
	p := f.checkpoint
	view := ports.StatusView{Task: ports.TaskSummary{Task: p.Task, State: p.Status, Updated: p.Updated}}
	if f.cluster && !r.Overview && !r.Surface {
		view.SummaryParent = &p
	} else {
		view.Parent = &p
	}
	return view, nil
}

func (f parallelStatusFixture) ActionItems(_ context.Context, _ ports.Caller, req ports.ActionItemsRequest) (ports.ActionItemsPage, error) {
	var page ports.ActionItemsPage
	if req.ParentID != nil && *req.ParentID == f.checkpoint.Task.ID && f.gap.TaskID != "" {
		page.MissingSources = []ports.ActionItemGap{f.gap}
	}
	return page, nil
}

func (parallelStatusFixture) Inbox(context.Context, ports.Caller, ports.InboxRequest) (ports.Page[ports.Question], error) {
	return ports.Page[ports.Question]{}, nil
}

func (f parallelStatusFixture) Authorize(_ context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if req.Task != nil && req.Task.TaskID == f.hidden {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrForbidden, nil)
	}
	return ports.AuthorizedScope{}, nil
}

// Match the documented example. Only join consumes alpha. beta and gamma
// are independent and the verifier has a separate checkpoint node.
func parallelCheckpoint(t *testing.T, mode any, states map[string]string) ports.ParentSnapshot {
	t.Helper()
	return parallelGraph(t, mode, []map[string]any{
		{"id": "alpha", "spec": map[string]any{}}, {"id": "beta", "spec": map[string]any{}},
		{"id": "gamma", "spec": map[string]any{}}, {"id": "join", "depends_on": []string{"alpha"}, "spec": map[string]any{}},
	}, states)
}

func parallelGraph(t *testing.T, mode any, nodes []map[string]any, states map[string]string) ports.ParentSnapshot {
	t.Helper()
	draft, err := contract.Encode(map[string]any{"max_parallel": mode, "parent": map[string]any{}, "nodes": nodes})
	if err != nil {
		t.Fatal(err)
	}
	a := ports.ParentAdmission{Definition: ports.ParentDefinition{Document: parentfixture.Frozen(t, draft)},
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Key: "auto", Digest: "fixture"}}
	p, err := record.ParentForCreate(contract.Codec{}, a, "task-00000000000000000000000000000001", "local", "")
	if err != nil {
		t.Fatal(err)
	}
	for name, state := range states {
		if err := p.Nodes[name].Set("state", state); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.State.Set("nodes", p.Nodes); err != nil {
		t.Fatal(err)
	}
	doc, err := record.JSON(p.State)
	if err != nil {
		t.Fatal(err)
	}
	p, err = record.DecodeParent(p.Task.ID, p.Task.Owner, string(p.SpecDoc), p.SpecDigest, doc, false, 0, record.Now())
	if err != nil {
		t.Fatal(err)
	}
	return p.ParentSnapshot
}

func (f parallelStatusFixture) call(t *testing.T, op ports.Operation, args map[string]any, out any) {
	t.Helper()
	g := gateway.Gateway{Backend: gateway.Backend{Queries: f, Authorizer: f, Projector: presentation.New()}}
	args["task_id"] = string(f.checkpoint.Task.ID)
	raw := g.Call(t.Context(), auth.LocalCaller(), op, args)
	if !raw.OK {
		t.Fatalf("%s: %+v", op, raw.Error)
	}
	if err := json.Unmarshal(raw.Data, out); err != nil {
		t.Fatalf("%s: %v, %s", op, err, raw.Data)
	}
	if bytes.Contains(raw.Data, []byte("fixture-private")) {
		t.Fatal("status exposed a private diagnostic or placement")
	}
}

func (f parallelStatusFixture) read(t *testing.T, overview bool) presentation.ParentOverview {
	t.Helper()
	var out presentation.ParentOverview
	f.call(t, ports.OpStatus, map[string]any{"overview": overview}, &out)
	if out.Summary == nil {
		t.Fatalf("missing status summary, overview=%v", overview)
	}
	return out
}

func (f parallelStatusFixture) surface(t *testing.T) presentation.TaskSurface {
	t.Helper()
	var out presentation.TaskSurface
	f.call(t, ports.OpTaskSurface, map[string]any{}, &out)
	if out.Summary == nil {
		t.Fatal("missing task surface summary")
	}
	return out
}

func checkParallelStatusExample(t *testing.T, got *presentation.ParentParallelism) {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/parent-child-tasks.md")
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := contract.CanonicalJSON(wire)
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range strings.Split(string(doc), "```json\n")[1:] {
		snippet, _, closed := strings.Cut(block, "```")
		if !closed || !strings.Contains(snippet, "checkpoint_estimate") {
			continue
		}
		example, err := contract.CanonicalJSON([]byte(snippet))
		if err != nil || !bytes.Equal(actual, example) {
			t.Fatalf("documented checkpoint differs from status: %v\n%s\n%s", err, example, actual)
		}
		return
	}
	t.Fatal("missing checkpoint example")
}

func TestAutoParallelStatus(t *testing.T) {
	t.Run("checkpoint and estimate on both routes", func(t *testing.T) {
		p := parallelCheckpoint(t, "auto", map[string]string{"alpha": "running", "beta": "unknown"})
		for _, overview := range []bool{false, true} {
			out := (parallelStatusFixture{checkpoint: p}).read(t, overview)
			v := out.Summary.Parallelism
			if v == nil || v.Mode != "auto" || v.Source != "checkpoint_estimate" ||
				v.Width != 3 || v.Recommended != 2 || v.GraphLimit != 3 || v.Occupied != 2 ||
				v.Ready != 1 || v.WaitingDependencies != 1 || v.DependencyUnknown != 0 ||
				v.ResourceStatus != "unknown" || !slices.Contains(v.UnknownSignals, "runtime_parallelism") ||
				v.CapacityLimited != 0 || v.AdditionalUpperBound != 1 || v.FinalGate != "waiting_dependencies" {
				t.Fatalf("overview=%v: %+v", overview, v)
			}
			if overview {
				checkParallelStatusExample(t, v)
				label := presentation.ParentSummaryText(out)
				if out.Capacity == nil || out.Capacity.Occupied != v.Occupied || out.Capacity.Limit != v.GraphLimit ||
					!strings.Contains(label, "2/3 slots occupied") || !strings.Contains(label, "resources unknown") {
					t.Fatalf("CLI and graph counters disagree: %s, %+v", label, out.Capacity)
				}
			}
		}
	})

	t.Run("saturated graph retains uncertain and resetting slots", func(t *testing.T) {
		p := parallelCheckpoint(t, "auto", map[string]string{"alpha": "reserved", "beta": "unknown", "join": "resetting"})
		out := (parallelStatusFixture{checkpoint: p}).read(t, true)
		v := out.Summary.Parallelism
		if v.Occupied != 3 || v.CapacityLimited != 1 || v.Ready != 1 || v.AdditionalUpperBound != 0 ||
			out.Children[2].Handoff.Wait != "graph_capacity" {
			t.Fatalf("lost reservation or gate: %+v", out)
		}
	})

	t.Run("cluster rejection is historical and upstream needs a fresh observation", func(t *testing.T) {
		p := parallelCheckpoint(t, "auto", map[string]string{"alpha": "passed"})
		node := ports.NodeID("fixture-private-site")
		for i := range p.Definition.Children {
			p.Definition.Children[i].Execution = &node
		}
		p.Children[1].Document = ports.JSONDocument(`{"error":"NODE_CAPACITY","detail":"fixture-private-diagnostic"}`)
		p.Children[2].Document = ports.JSONDocument(`{"error":"NODE_UNAVAILABLE"}`)
		for _, overview := range []bool{false, true} {
			out := (parallelStatusFixture{checkpoint: p, cluster: true}).read(t, overview)
			v := out.Summary.Parallelism
			if v.Ready != 2 || v.DependencyUnknown != 1 || v.WaitingDependencies != 0 || v.Occupied != 0 ||
				v.LastNodeCapacity != 1 || v.LastNodeUnavailable != 1 || v.ResourceStatus != "unknown" ||
				!slices.Contains(v.UnknownSignals, "node_capacity") || slices.Contains(v.UnknownSignals, "runtime_parallelism") {
				t.Fatalf("unverified dependency or placement reported as available: %+v", v)
			}
			if overview && out.Children[3].Handoff.Wait != "dependency_unknown" {
				t.Fatalf("a saved pass replaced the scheduler's recheck: %+v", out.Children[3])
			}
		}
	})

	t.Run("final waits for current observations then holds one slot", func(t *testing.T) {
		states := map[string]string{"alpha": "passed", "beta": "passed", "gamma": "passed", "join": "passed"}
		f := parallelStatusFixture{checkpoint: parallelCheckpoint(t, "auto", states)}
		if v := f.read(t, false).Summary.Parallelism; v.FinalGate != "dependency_unknown" || v.Ready != 0 || v.Occupied != 0 {
			t.Fatalf("checkpoint authorized final: %+v", v)
		}
		if v := f.read(t, true); v.FinalAcceptance.Handoff.Wait != "dependency_unknown" {
			t.Fatalf("final verifier assumed upstream checks were current: %+v", v.FinalAcceptance)
		}
		states[contract.FinalChild] = "running"
		f.checkpoint = parallelCheckpoint(t, "auto", states)
		if v := f.read(t, true).Summary.Parallelism; v.Occupied != 1 || v.Ready != 0 || v.Width != 3 || v.FinalGate != "" {
			t.Fatalf("final accounting: %+v", v)
		}
		states[contract.FinalChild] = "unknown"
		f.checkpoint = parallelCheckpoint(t, "auto", states)
		if v := f.read(t, true).Summary.Parallelism; v.Occupied != 1 || v.FinalGate != "" {
			t.Fatalf("persisted unknown verifier lost its slot: %+v", v)
		}
	})

	t.Run("source gaps", testParallelSourceGaps)

	t.Run("partial visibility and old graphs", func(t *testing.T) {
		p := parallelCheckpoint(t, "auto", nil)
		for _, id := range []ports.TaskID{p.Children[1].Task.ID, p.Final.Task.ID} {
			f := parallelStatusFixture{checkpoint: p, hidden: id}
			if f.read(t, false).Summary.Parallelism != nil {
				t.Fatal("status disclosed a filtered graph total")
			}
			if o := f.read(t, true); o.Summary.Parallelism != nil || o.Capacity != nil {
				t.Fatal("overview disclosed a filtered graph total")
			}
		}
		p.Stop = true
		if v := (parallelStatusFixture{checkpoint: p}).read(t, true).Summary.Parallelism; v.Ready != 0 || v.AdditionalUpperBound != 0 {
			t.Fatalf("STOP suggested a launch: %+v", v)
		}
		for _, n := range []int{1, 16} {
			f := parallelStatusFixture{checkpoint: parallelCheckpoint(t, n, nil)}
			o := f.read(t, true)
			if o.Summary.Parallelism != nil || f.read(t, false).Summary.Parallelism != nil || o.Capacity == nil || o.Capacity.Limit != n {
				t.Fatalf("numeric mode %d changed: %+v", n, o)
			}
		}
	})
}

func testParallelSourceGaps(t *testing.T) {
	t.Run("waiting for input across all reads", func(t *testing.T) {
		p := parallelCheckpoint(t, "auto", map[string]string{"alpha": "waiting_input"})
		gap := ports.ActionItemGap{TaskID: p.Children[0].Task.ID, Code: "source_unavailable"}
		f := parallelStatusFixture{checkpoint: p, cluster: true, gap: gap}
		status := f.read(t, false).Summary.Parallelism
		overview := f.read(t, true)
		surface := f.surface(t)
		if status == nil || status.Occupied != 0 || !reflect.DeepEqual(status, overview.Summary.Parallelism) ||
			overview.Capacity == nil || overview.Capacity.Occupied != 0 || !reflect.DeepEqual(status, surface.Summary.Parallelism) {
			t.Fatalf("waiting input created a reservation: status=%+v overview=%+v capacity=%+v surface=%+v",
				status, overview.Summary.Parallelism, overview.Capacity, surface.Summary.Parallelism)
		}
		if m := overview.Children[0]; m.Status != "unknown" || m.Handoff == nil || m.Handoff.Wait != "observation_unknown" {
			t.Fatalf("missing source observation lost: %+v", m)
		}
		if surface.Members[0].Status != "unknown" || surface.Personal == nil || surface.Personal.State != "partial" ||
			len(surface.Personal.MissingSources) != 1 || surface.Personal.MissingSources[0].Code != gap.Code {
			t.Fatalf("missing source on task surface: %+v", surface)
		}
		for _, summary := range []*presentation.ParentSummary{overview.Summary, surface.Summary} {
			if a := summary.Primary; a.Status != "unknown" || a.LastKnown == nil || a.LastKnown.Status != "waiting_input" {
				t.Fatalf("last checkpoint missing from attention: %+v", a)
			}
		}
		f.hidden = gap.TaskID
		if s := f.surface(t); s.Summary.Parallelism != nil || s.Personal == nil || len(s.Personal.MissingSources) != 0 {
			t.Fatalf("hidden gap disclosed a member on task surface: %+v", s)
		}
	})

	t.Run("manual acceptance leaves the sixteenth slot free", func(t *testing.T) {
		var nodes []map[string]any
		states := make(map[string]string)
		for i := range 17 {
			key := fmt.Sprintf("child%02d", i)
			nodes = append(nodes, map[string]any{"id": key, "spec": map[string]any{}})
			if i < 15 {
				states[key] = "running"
			}
		}
		states["child15"] = "awaiting_acceptance"
		p := parallelGraph(t, "auto", nodes, states)
		f := parallelStatusFixture{checkpoint: p, gap: ports.ActionItemGap{TaskID: p.Children[15].Task.ID, Code: "source_binding_unavailable"}}
		o := f.read(t, true)
		v := o.Summary.Parallelism
		if v == nil || v.Width != 17 || v.GraphLimit != 16 || v.Occupied != 15 || v.Ready != 1 ||
			v.CapacityLimited != 0 || v.AdditionalUpperBound != 1 || o.Capacity == nil || o.Capacity.Occupied != 15 || o.Capacity.Limit != 16 {
			t.Fatalf("false capacity limit at manual acceptance: %+v, %+v", v, o.Capacity)
		}
		if h := o.Children[16].Handoff; h == nil || h.Wait != "scheduler" || o.Children[15].Status != "unknown" {
			t.Fatalf("pending member lost its slot: %+v", o.Children[15:])
		}
	})

	t.Run("stale final acceptance", func(t *testing.T) {
		p := parallelCheckpoint(t, "auto", map[string]string{"alpha": "passed", "beta": "passed", "gamma": "passed",
			"join": "passed", contract.FinalChild: "awaiting_acceptance"})
		f := parallelStatusFixture{checkpoint: p, cluster: true, gap: ports.ActionItemGap{TaskID: p.Final.Task.ID, Code: "checkpoint_stale"}}
		status := f.read(t, false).Summary.Parallelism
		o := f.read(t, true)
		if status == nil || status.Occupied != 0 || !reflect.DeepEqual(status, o.Summary.Parallelism) || o.Capacity == nil || o.Capacity.Occupied != 0 {
			t.Fatalf("stale acceptance acquired a slot: status=%+v overview=%+v capacity=%+v", status, o.Summary.Parallelism, o.Capacity)
		}
		if row := o.FinalAcceptance; row == nil || row.Status != "unknown" || row.Reason != string(ports.ErrExecutionUnknown) ||
			o.Summary.Primary.LastKnown == nil || o.Summary.Primary.LastKnown.Status != "awaiting_acceptance" {
			t.Fatalf("lost stale final warning: %+v, %+v", row, o.Summary.Primary)
		}
	})

	t.Run("running prerequisite stays a known dependency wait", func(t *testing.T) {
		p := parallelCheckpoint(t, "auto", map[string]string{"alpha": "running"})
		f := parallelStatusFixture{checkpoint: p, gap: ports.ActionItemGap{TaskID: p.Children[0].Task.ID, Code: "source_unavailable"}}
		o := f.read(t, true)
		v := o.Summary.Parallelism
		if v == nil || v.Occupied != 1 || v.WaitingDependencies != 1 || v.DependencyUnknown != 0 || v.Ready != 2 ||
			o.Children[0].Status != "unknown" || o.Children[3].Handoff == nil || o.Children[3].Handoff.Wait != "dependencies" {
			t.Fatalf("checkpoint dependency and handoff disagree: %+v, %+v", v, o.Children[3])
		}
	})
}
