package contract_test

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestTransportErrorClassification(t *testing.T) {
	for _, code := range contract.ErrorCodesForTest() {
		t.Run(string(code), func(t *testing.T) {
			err := contract.Error(code, nil)
			result := envelope.FromError(err)
			if code != result.Error.Code || code != envelope.SafeCode(code) ||
				contract.ExitCode(err) != envelope.ExitCode(code) ||
				contract.HTTPStatus(err) != envelope.HTTPStatus(result) {
				t.Fatalf("transport classification drift for %s: %+v", code, result)
			}
		})
	}
	unknown := ports.ErrorCode("UNRECOGNIZED_CODE")
	if envelope.SafeCode(unknown) != ports.ErrInternal ||
		envelope.ExitCode(unknown) != 5 ||
		envelope.HTTPStatus(envelope.Fail(unknown, "", nil)) != 500 ||
		envelope.DefaultMessage(unknown) != contract.Error(ports.ErrInternal, nil).Message {
		t.Fatal("unknown codes must use internal error classification")
	}
}
