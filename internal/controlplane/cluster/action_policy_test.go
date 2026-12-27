package cluster

import (
	"context"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type admissionPolicyAuthority struct {
	ServiceAuthority
	replay *ports.AdmissionReceipt
}

func (a *admissionPolicyAuthority) FindClusterRequest(context.Context, ports.RequestIntent) (*ports.AdmissionReceipt, error) {
	return a.replay, nil
}

func TestAdmissionPolicyHoldsNewSubmissionAndAllowsRetainedReceipt(t *testing.T) {
	policy, err := contract.ParseActionPolicy([]byte(`{"version":1,"actions":{"task_admission":"ASK"}}`))
	if err != nil {
		t.Fatal(err)
	}
	authority := &admissionPolicyAuthority{}
	service := Service{Authority: authority, Auth: observerStatusScope{}, ActionPolicy: policy}
	caller := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginREST, Principal: "fixture"}
	key, node := ports.RequestKey("fixture-admission"), ports.NodeID("fixture-node")
	req := ports.SubmitRequest{Key: &key, SpecSource: ports.SpecSource{RepoAlias: "fixture-repo", Node: &node, RawSpec: []byte(`{"schema_version":1}`)}}

	_, err = service.Submit(t.Context(), caller, req)
	if err == nil || errorCode(err) != ports.ErrForbidden || !strings.Contains(contract.PublicError(err).Message, "approval") {
		t.Fatalf("fresh submission was not held: %v", err)
	}
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask}
	authority.replay = &ports.AdmissionReceipt{Task: task}
	out, err := service.Submit(t.Context(), caller, req)
	if err != nil || out.Task.ID != task.ID {
		t.Fatalf("retained receipt was not returned: %+v, %v", out, err)
	}
}
