package sqlite

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestPublicationPushFailureClassifiesBoundReceipts(t *testing.T) {
	task := ports.TaskBinding{ID: fixtureTask, Repository: ports.Repository{Key: "fixture-repo"}}
	inputs := ports.InputSnapshot{Revision: 1, Digest: record.Digest([]byte("fixture inputs"))}
	send := publicationSend{
		Push: ports.PublicationPush{Run: r2Run, LandingPush: ports.LandingPush{
			Target: "refs/heads/main", Head: ports.GitOID(strings.Repeat("a", 40)), Remote: record.Digest([]byte("fixture remote")),
		}},
		Inputs: publicationInput{Revision: inputs.Revision, Digest: inputs.Digest},
		Owner:  "fixture-owner", Revision: 2,
	}
	host := hostReceipt{Send: &send}
	var err error
	send.Push.ID, err = publicationSendID(task, host, send)
	must(t, err)

	for _, tc := range []struct {
		name, disposition string
		nonFastForward    bool
		mutate            func(*ports.InputSnapshot, *ports.LandingReceipt)
		failure, reject   ports.ErrorCode
	}{
		{name: "sent", disposition: "pushed"},
		{name: "observed", disposition: "observed"},
		{name: "not sent", disposition: "not_sent", failure: ports.ErrHostPushFailed},
		{name: "failed", disposition: "failed", failure: ports.ErrHostPushFailed},
		{name: "non-fast-forward", disposition: "failed", nonFastForward: true, failure: ports.ErrLandingRepairRequired},
		{name: "unresolved", disposition: "pending", reject: ports.ErrRequestUnresolved},
		{name: "conflicting disposition", disposition: "pushed", nonFastForward: true, reject: ports.ErrInvalidEvidence},
		{name: "different inputs", disposition: "pushed", reject: ports.ErrInvalidEvidence,
			mutate: func(snapshot *ports.InputSnapshot, _ *ports.LandingReceipt) { snapshot.Revision++ }},
		{name: "different intent", disposition: "pushed", reject: ports.ErrInvalidEvidence,
			mutate: func(_ *ports.InputSnapshot, receipt *ports.LandingReceipt) { receipt.Intent = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := inputs
			receipt := ports.LandingReceipt{Push: tc.disposition, NonFastForward: tc.nonFastForward,
				Intent: send.Push.ID, Target: send.Push.Target, Head: send.Push.Head}
			if tc.mutate != nil {
				tc.mutate(&snapshot, &receipt)
			}
			failure, err := publicationPushFailure(task, host, snapshot, &receipt)
			if failure != tc.failure || (tc.reject == "" && err != nil) || (tc.reject != "" && !record.Is(err, tc.reject)) {
				t.Fatalf("push result = %q, %v, want %q, %q", failure, err, tc.failure, tc.reject)
			}
		})
	}
}
