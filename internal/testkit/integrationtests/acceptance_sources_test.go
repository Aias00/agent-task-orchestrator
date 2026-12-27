package integrationtests

import (
	"bytes"
	"context"
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type hideAcceptanceMaterials struct{ ports.Authorizer }

func (a hideAcceptanceMaterials) Authorize(ctx context.Context, request ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if request.Operation == ports.OpInputList || request.Operation == ports.OpTrace {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrForbidden, nil)
	}
	return a.Authorizer.Authorize(ctx, request)
}

func TestAcceptanceSourceProvenance(t *testing.T) {
	r := newReviewRegression(t, nil, nil, func(c map[string]any) {
		c["acceptance"] = []map[string]any{
			{"id": "fixture", "kind": "command", "description": "fixture check", "checks": [][]string{{"fixture-check"}}, "source": "task_contract"},
			{"id": "manual", "kind": "manual", "description": "inspect fixture output"},
		}
	})
	caller := auth.LocalCaller()
	spec := r.prep.Frozen.Digest
	target := map[string]any{"task_id": string(taskOne)}
	source := func(id ports.TaskID, checksum ports.SHA256, text string) map[string]any {
		return map[string]any{"version": 1, "system": "ato", "scope": "acceptance", "project": string(id), "locator": "fixture",
			"checksum": string(checksum), "applicability": "criterion", "witness": "task_input",
			"excerpt_sha256": string(contract.SHA256([]byte(text)))}
	}
	add := func(key, text string, checksum ports.SHA256, supersedes string) ports.InputRecord {
		t.Helper()
		args := map[string]any{"task_id": string(taskOne), "request_id": key, "text": text, "source_ref": source(taskOne, checksum, text)}
		if supersedes != "" {
			args["supersedes_input_id"] = supersedes
		}
		reply := r.gw.Call(r.ctx, caller, ports.OpInputAdd, args)
		requireReply(t, reply, "")
		return decode[ports.InputRecord](t, reply.Data)
	}
	first := add("provenance-initial", "Initial acceptance clarification", spec, "")
	second := add("provenance-revised", "Superseding acceptance clarification", spec, first.ID)
	requireReply(t, r.gw.Call(r.ctx, caller, ports.OpInputAdd, map[string]any{"task_id": string(taskOne),
		"request_id": "provenance-withdraw", "withdraw_input_id": second.ID}), "")
	stale := add("provenance-stale", "Earlier spec information", contract.SHA256([]byte("older contract")), "")
	const currentText = "Current acceptance clarification"
	ref, err := contract.Encode(source(taskOne, spec, currentText))
	must(t, err)
	var stdout, stderr bytes.Buffer
	options := cli.Options{Gateway: r.gw, Out: &stdout, Err: &stderr}
	if code := cli.Run(r.ctx, options, []string{"input-add", string(taskOne), "--request-id", "provenance-current",
		"--text", currentText, "--source-ref", string(ref)}); code != 0 {
		t.Fatalf("CLI input source failed: %s %s", stdout.String(), stderr.String())
	}
	current := decode[ports.InputRecord](t, decode[envelope.Result](t, stdout.Bytes()).Data)
	stdout.Reset()
	stderr.Reset()
	requireReply(t, r.gw.Call(r.ctx, caller, ports.OpInputAdd, map[string]any{"task_id": string(taskOne),
		"request_id": "provenance-cross-task", "text": "Foreign task information",
		"source_ref": source(taskTwo, spec, "Foreign task information")}), ports.ErrBindingChanged)
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted,
			AcceptanceSuggestions: []string{"manual", "fixture", "foreign"}}
	}
	r.run(t, "completed", "")
	type criterion struct {
		ID         string                   `json:"criterion_id"`
		State      string                   `json:"state"`
		Provenance []ports.AcceptanceSource `json:"provenance"`
		Evidence   struct {
			Event ports.EventID `json:"event_id"`
		}
	}
	type status struct {
		Criteria []criterion `json:"criterion_evidence"`
	}
	reply := r.gw.Call(r.ctx, caller, ports.OpStatus, target)
	requireReply(t, reply, "")
	expected := decode[status](t, reply.Data)
	if len(expected.Criteria) != 2 || expected.Criteria[0].Evidence.Event == 0 {
		t.Fatalf("missing bound evidence: %s", reply.Data)
	}
	p := expected.Criteria[0].Provenance
	if len(p) != 6 || p[0].Kind != "task_contract" || p[0].Task != taskOne || p[0].Spec != spec || p[0].State != "verified" ||
		p[1].State != "superseded" || p[1].InputID != first.ID || p[2].State != "withdrawn" || p[2].InputID != second.ID ||
		p[3].State != "stale_spec" || p[3].InputID != stale.ID || p[4].State != "verified" || p[4].InputID != current.ID ||
		p[4].Covered == nil || !*p[4].Covered || p[5].Kind != "worker_suggestion" || p[5].State != "suggested" ||
		p[5].Event == 0 || p[5].Run != runOne {
		t.Fatalf("wrong source bindings: %s", reply.Data)
	}
	manual := expected.Criteria[1]
	if manual.State != "pending" || len(manual.Provenance) != 2 || manual.Provenance[0].State != "unknown" ||
		manual.Provenance[1].State != "suggested" || manual.Evidence.Event != 0 {
		t.Fatalf("worker suggestion altered manual acceptance: %+v", manual)
	}
	if code := cli.Run(r.ctx, options, []string{"status", string(taskOne)}); code != 0 {
		t.Fatalf("CLI status failed: %s %s", stdout.String(), stderr.String())
	}
	if got := decode[status](t, decode[envelope.Result](t, stdout.Bytes()).Data); !reflect.DeepEqual(expected, got) {
		t.Fatalf("CLI provenance differs from status: %+v", got)
	}
	rest := replyFrom(t, r.handler(), request(r.ctx, "GET", "/api/v1/tasks/"+string(taskOne), "", ""))
	requireReply(t, rest, "")
	if got := decode[status](t, rest.Data); !reflect.DeepEqual(expected, got) {
		t.Fatalf("REST provenance differs from CLI: %+v", got)
	}
	reply = r.gw.Call(r.ctx, caller, ports.OpEvidence, map[string]any{"task_id": string(taskOne), "section": "spec"})
	requireReply(t, reply, "")
	frozen := decode[struct {
		Document struct {
			Digest ports.SHA256 `json:"spec_sha256"`
			Spec   struct {
				Worker struct {
					Authorization string `json:"authorization"`
					Acceptance    []struct{ ID, Source string }
				} `json:"worker_contract"`
			}
		}
	}](t, reply.Data).Document
	if frozen.Digest != p[0].Spec || frozen.Spec.Worker.Authorization != r.prep.Frozen.Contract.Authorization ||
		len(frozen.Spec.Worker.Acceptance) != 2 || frozen.Spec.Worker.Acceptance[0].Source != "task_contract" {
		t.Fatalf("source did not resolve to frozen authorization material: %s", reply.Data)
	}
	reply = r.gw.Call(r.ctx, caller, ports.OpEvidence, map[string]any{"task_id": string(taskOne),
		"section": "trace", "run_id": string(p[5].Run), "event_id": int64(p[5].Event)})
	requireReply(t, reply, "")
	if event := decode[ports.TimelinePage](t, reply.Data).Event; event == nil || event.ID != p[5].Event || event.Kind != "worker_finished" {
		t.Fatalf("worker suggestion did not resolve to the result receipt: %s", reply.Data)
	}
	surface := r.gw.Call(r.ctx, caller, ports.OpTaskSurface, target)
	requireReply(t, surface, "")
	if got := decode[struct{ Task status }](t, surface.Data).Task; !reflect.DeepEqual(expected, got) {
		t.Fatalf("workbench task projection lost sources: %s", surface.Data)
	}
	r.app.Authorization = hideAcceptanceMaterials{r.app.Authorization}
	r.queries.Auth = hideAcceptanceMaterials{r.queries.Auth}
	reply = r.gw.Call(r.ctx, caller, ports.OpStatus, target)
	requireReply(t, reply, "")
	if got := decode[status](t, reply.Data).Criteria[0].Provenance; len(got) != 2 ||
		got[1].State != "forbidden" || got[1].InputID != "" || got[1].Task != "" || got[1].Event != 0 {
		t.Fatalf("forbidden source identifiers exposed: %s", reply.Data)
	}
}
