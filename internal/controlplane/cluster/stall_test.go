package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestStallAuthorityAndExactRunFence(t *testing.T) {
	var evidence ports.NodeEvidence
	var received ports.NodeEvidenceRequest
	service, target, active, caller := standaloneEvidenceService(t, "blocked", standaloneEvidenceRPC{
		read: func(q ports.NodeEvidenceRequest) ports.NodeEvidence { received = q; return evidence },
	})
	section := ports.EvidenceStallDiagnosis
	request := ports.EvidenceRequest{Target: ports.TaskTarget{TaskID: target.ID}, Section: &section}
	rev := ports.Revision(12)
	obs := task.StallObservation{Current: &active}
	obs.Facts.State = "blocked"
	obs.Facts.Binding = task.StallBinding{Task: target.ID, Revision: &rev, Run: active}
	read := func() (ports.EvidenceView, error) {
		doc, err := json.Marshal(obs)
		if err != nil {
			t.Fatal(err)
		}
		evidence.Evidence = &ports.EvidenceView{Target: target, Section: section, Document: doc}
		return service.Evidence(t.Context(), caller, request)
	}
	result, err := read()
	if err != nil || received.Evidence == nil || received.Evidence.Timeline != nil || !bytes.Contains(result.Document, []byte("stall_diagnosis")) {
		t.Fatalf("node diagnosis %s %v", result.Document, err)
	}
	old := ports.RunID("run-00000000000000000000000000000003")
	request.Run = &old
	if _, err = read(); errorCode(err) != ports.ErrBindingChanged {
		t.Fatalf("accepted another run: %v", err)
	}
	obs.Facts.Binding.Run = old
	obs.Facts.Historical = true
	result, err = read()
	if err != nil || !bytes.Contains(result.Document, []byte(`"historical":true`)) {
		t.Fatalf("historical view %s %v", result.Document, err)
	}
	obs.Current = &old
	if _, err = read(); errorCode(err) != ports.ErrBindingChanged {
		t.Fatalf("missed active run change: %v", err)
	}
}

type stallAuthority struct {
	ServiceAuthority
	row ports.ClusterTask
}

func (a *stallAuthority) ClusterTask(context.Context, ports.TaskID) (ports.ClusterTask, error) {
	return a.row, nil
}

func TestStallControlAndNodeReread(t *testing.T) {
	section := ports.EvidenceStallDiagnosis
	var observation task.StallObservation
	var target ports.TaskBinding
	var authority *stallAuthority
	var reads int
	var change func()
	rpc := standaloneEvidenceRPC{read: func(r ports.NodeEvidenceRequest) ports.NodeEvidence {
		reads++
		data, err := json.Marshal(observation)
		if err != nil {
			t.Fatal(err)
		}
		if reads == 1 && change != nil {
			change()
		}
		return ports.NodeEvidence{Evidence: &ports.EvidenceView{Target: target, Section: section, Document: data}}
	}}
	service, b, active, c := standaloneEvidenceService(t, "blocked", rpc)
	target = b
	authority = &stallAuthority{row: service.Authority.(observerStatusAuthority).task}
	service.Authority = authority
	original := authority.row
	revision := ports.Revision(9)
	observation.Current = &active
	observation.Facts.Binding = task.StallBinding{Task: b.ID, Run: active, Revision: &revision}
	observation.Facts.State = "completed"
	observation.Watermark = 18
	req := ports.EvidenceRequest{Target: ports.TaskTarget{TaskID: b.ID}, Section: &section}
	read := func() string {
		t.Helper()
		reads = 0
		out, e := service.Evidence(t.Context(), c, req)
		if e != nil || reads != 2 {
			t.Fatalf("read %d %v", reads, e)
		}
		return string(out.Document)
	}
	for _, state := range []ports.TaskState{"dispatch_unknown", "unknown", "reconciling", "stop_requested", "blocked", "completed"} {
		t.Run(string(state), func(t *testing.T) {
			authority.row = original
			authority.row.Status = state
			if state == "blocked" {
				reason := ports.ErrInputPending
				authority.row.Fault = &reason
			}
			doc := read()
			expect := map[ports.TaskState]string{"dispatch_unknown": "DISPATCH_UNKNOWN", "unknown": "reconcile_first", "reconciling": "reconcile_first", "stop_requested": "stop_requested", "blocked": "input_pending", "completed": "not_stalled"}[state]
			if !strings.Contains(doc, expect) {
				t.Fatalf("expected %s: %s", expect, doc)
			}
			if state == "unknown" || state == "dispatch_unknown" || state == "reconciling" {
				if strings.Contains(doc, "takeover_text") || !strings.Contains(doc, "reconcile_state") {
					t.Fatal(doc)
				}
			}
		})
	}
	fault := ports.ErrorCode("NODE_TIMEOUT")
	for _, reason := range []ports.ErrorCode{ports.ErrExecutionUnknown, "DISPATCH_UNKNOWN"} {
		authority.row.Fault = &fault
		observation.Facts.Uncertainty = reason
		if got := read(); !strings.Contains(got, string(reason)) || strings.Contains(got, "takeover_text") {
			t.Fatal(got)
		}
	}
	observation.Facts.Uncertainty = ""
	authority.row = original
	authority.row.Snapshot = &ports.StatusView{Document: []byte(`{"execution":{"run_id":"` + string(active) + `","state":"unknown"},"execution_uncertainty":{"execution":"unknown"}}`)}
	if doc := read(); !strings.Contains(doc, "reconcile_first") || strings.Contains(doc, "takeover_text") {
		t.Fatal("controller execution observation lost")
	}
	authority.row.Snapshot = &ports.StatusView{Document: []byte(`{"execution":{"run_id":"` + string(active) + `","state":"idle","stop_requested":true}}`)}
	if doc := read(); !strings.Contains(doc, "stop_requested") || strings.Contains(doc, "decide_review_budget") {
		t.Fatal("snapshot stop ignored")
	}
	authority.row = original
	if doc := read(); strings.Contains(doc, "reconcile_first") || strings.Contains(doc, "stop_requested") {
		t.Fatal("reconciliation did not clear")
	}
	authority.row = original
	authority.row.Status = "dispatch_unknown"
	prior := ports.RunID("run-00000000000000000000000000000004")
	req.Run = &prior
	observation.Facts.Historical = true
	observation.Facts.Binding.Run = prior
	if doc := read(); strings.Contains(doc, "reconcile_state") || strings.Contains(doc, "dispatch_unknown") {
		t.Fatal(doc)
	}
	req.Run = nil
	observation.Facts.Historical = false
	observation.Facts.Binding.Run = active
	for _, tc := range []struct {
		name   string
		modify func()
	}{
		{"authority state", func() { authority.row.Status = "dispatch_unknown" }},
		{"authority reason", func() {
			authority.row.Snapshot = &ports.StatusView{Document: []byte(`{"reason":"INPUT_PENDING","execution":{"run_id":"` + string(active) + `"}}`)}
		}},
		{"authority uncertainty", func() {
			authority.row.Snapshot = &ports.StatusView{Document: []byte(`{"execution":{"run_id":"` + string(active) + `","state":"unknown"}}`)}
		}},
		{"review event", func() { observation.Watermark++ }},
		{"task revision", func() { revision++ }},
		{"missing active", func() { authority.row.Snapshot = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority.row = original
			reads = 0
			change = tc.modify
			if tc.name == "missing active" {
				tc.modify()
			}
			out, e := service.Evidence(t.Context(), c, req)
			var api *ports.APIError
			if !errors.As(e, &api) || api.Code != ports.ErrBindingChanged || len(out.Document) != 0 {
				t.Fatalf("stale %v %s", e, out.Document)
			}
		})
	}
	authority.row = original
	authority.row.Placement.LocalTaskID = "task-00000000000000000000000000000005"
	observation.Facts.Binding.Task = authority.row.Placement.LocalTaskID
	observation.Facts.Refs = []task.StallEvidenceRef{{StallBinding: observation.Facts.Binding, Source: "run_record", Event: 8}}
	change = nil
	if doc := read(); strings.Contains(doc, string(authority.row.Placement.LocalTaskID)) || !strings.Contains(doc, string(b.ID)) {
		t.Fatal("unmapped node ID")
	}
	authority.row = original
	observation.Facts.Binding.Task = b.ID
	observation.Facts.Refs = nil
	change = func() { observation.Facts.Binding.Revision = nil }
	if doc := read(); !strings.Contains(doc, "node_version_unavailable") || strings.Contains(doc, "takeover_text") || !strings.Contains(doc, `"exportable":false`) {
		t.Fatal("missing node version accepted")
	}
}

type memberStallReader struct {
	ports.NodeRPC
	read func(ports.ParentFence) ports.NodeEvidence
}

func (m memberStallReader) ChildEvidence(_ context.Context, _ ports.NodeBinding, fence ports.ParentFence, _ ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	return m.read(fence), nil
}

type stallGrant struct {
	root, child ports.TaskBinding
	revoked     bool
}

func (g *stallGrant) Authorize(_ context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if r.Task != nil && r.Task.TaskID == g.root.ID && (r.Task.ChildTaskID == nil || !g.revoked) {
		return ports.AuthorizedScope{Task: &g.root}, nil
	}
	if r.Task != nil && r.Task.TaskID == g.child.ID && !g.revoked {
		return ports.AuthorizedScope{Task: &g.child}, nil
	}
	return ports.AuthorizedScope{}, &ports.APIError{Code: ports.ErrForbidden}
}

func TestStallMemberNodeFenceAndAuthorization(t *testing.T) {
	b := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "pinned"}
	repo := ports.Repository{Alias: "demo", Root: "/mount/node/fixture", Key: "/mount/node/fixture/.git"}
	pid := ports.TaskID("task-00000000000000000000000000000001")
	run := ports.RunID("run-00000000000000000000000000000001")
	part := func(name string, id ports.TaskID) ports.ChildSnapshot {
		return ports.ChildSnapshot{Task: ports.TaskBinding{ID: id, Kind: ports.ChildTask, ChildName: name, ParentID: &pid, Owner: "bot", Repository: repo}, RunID: &run}
	}
	a, bad := part("first", "task-00000000000000000000000000000002"), part("second", "task-00000000000000000000000000000003")
	spec := ports.FrozenSpec{Repo: repo, Document: ports.JSONDocument(`{"repo":"/mount/node/fixture","worker_contract":{"objective":"fixture"}}`)}
	spec.Digest = contract.SHA256(spec.Document)
	spec.Contract.Objective = "authorized goal"
	generation := ports.Generation(2)
	a.Generation = generation
	a.Task.Generation = &generation
	a.State = "running"
	a.Task.Node = &b
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: pid, Kind: ports.ParentTask, Owner: "bot", Repository: repo},
		Definition: ports.ParentDefinition{Spec: spec, MaxParallel: 1, Children: []ports.ChildDefinition{{Name: "first", Execution: &b.Node, Spec: spec}, {Name: "second", Execution: &b.Node, Spec: spec}},
			NodeRepositories: map[ports.NodeID]ports.Repository{b.Node: repo}}, Children: []ports.ChildSnapshot{a, bad}, Final: ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: parent.Final, Kind: ports.FinalTask}},
		Document: ports.JSONDocument(`{"nodes":{"first":{},"second":{},"__final__":{}}}`)}
	authority := clusterReviewAuthority{historyListFixture: historyListFixture{parents: map[ports.TaskID]ports.ParentSnapshot{pid: p}},
		node: ports.NodeObservation{Binding: b}, members: map[ports.TaskID]ports.TaskBinding{a.Task.ID: a.Task, bad.Task.ID: bad.Task}}

	grants := &stallGrant{root: p.Task, child: a.Task}
	rev := ports.Revision(10)
	section := ports.EvidenceStallDiagnosis
	req := ports.EvidenceRequest{Target: ports.TaskTarget{TaskID: pid, ChildTaskID: &a.Task.ID}, Section: &section}
	var active task.StallObservation
	active.Facts.Binding = task.StallBinding{Task: pid, Child: a.Task.ID, Generation: &generation, Run: run, Revision: &rev}
	active.Facts.State = "running"
	active.Current = &run
	active.Watermark = 36
	var hook func()
	var reads int
	rpc := memberStallReader{read: func(control ports.ParentFence) ports.NodeEvidence {
		reads++
		if control.Generation != 2 || control.RunID == nil || *control.RunID != run {
			t.Fatal("incorrect node fence")
		}
		doc, e := json.Marshal(active)
		if e != nil {
			t.Fatal(e)
		}
		if reads == 1 && hook != nil {
			hook()
		}
		return ports.NodeEvidence{Evidence: &ports.EvidenceView{Target: a.Task, Section: section, Document: doc}}
	}}
	svc := Service{Authority: authority, Auth: grants, NodesRPC: rpc, RPCTimeout: time.Second}
	invoke := func() (ports.EvidenceView, error) {
		reads = 0
		return svc.Evidence(t.Context(), ports.Caller{Authority: ports.ClusterAuthority}, req)
	}
	req.Target.ChildTaskID = nil
	out, err := invoke()
	if err != nil || reads != 0 || !bytes.Contains(out.Document, []byte("authorized goal")) || bytes.Contains(out.Document, []byte(bad.Task.ID)) {
		t.Fatalf("root projection %v %s", err, out.Document)
	}
	req.Target.ChildTaskID = &a.Task.ID
	deferred := p
	deferred.Children = slices.Clone(p.Children)
	deferred.Children[0].RunID = nil
	deferred.Children[0].State = "pending"
	authority.parents[pid] = deferred
	unborn, e := invoke()
	if e != nil || reads != 0 || !bytes.Contains(unborn.Document, []byte("authorized goal")) || bytes.Contains(unborn.Document, []byte(bad.Task.ID)) {
		t.Fatalf("unadmitted projection %v %s", e, unborn.Document)
	}
	authority.parents[pid] = p
	view, e := invoke()
	if e != nil || reads != 2 || !bytes.Contains(view.Document, []byte("parent_checkpoint")) || bytes.Contains(view.Document, []byte(bad.Task.ID)) {
		t.Fatalf("visible member %v %d %s", e, reads, view.Document)
	}
	for _, tc := range []struct {
		key  string
		hook func()
	}{
		{"review", func() { active.Watermark++ }},
		{"generation", func() {
			updated := p
			updated.Children = append([]ports.ChildSnapshot{}, p.Children...)
			updated.Children[0].Generation++
			authority.parents[pid] = updated
		}},
		{"graph_revision", func() { updated := p; updated.Epoch++; authority.parents[pid] = updated }},
		{"permission", func() { grants.revoked = true }},
	} {
		t.Run(tc.key, func(t *testing.T) {
			hook = tc.hook
			authority.parents[pid] = p
			grants.revoked = false
			got, err := invoke()
			if err == nil || len(got.Document) != 0 {
				t.Fatalf("returned stale member %v %s", err, got.Document)
			}
			if tc.key != "permission" && errorCode(err) != ports.ErrBindingChanged {
				t.Fatal(err)
			}
		})
	}
	authority.parents[pid] = p
	req.Target.ChildTaskID = nil
	hook = nil
	got, err := invoke()
	if err != nil || bytes.Contains(got.Document, []byte(a.Task.ID)) || bytes.Contains(got.Document, []byte(bad.Task.ID)) {
		t.Fatalf("unreadable member escaped: %s %v", got.Document, err)
	}
}
