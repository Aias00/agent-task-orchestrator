package provider

import (
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Only Pi's final assistant error in a settled native event stream is examined.
// The full diagnostic and gateway request ID are never part of the grouping key.
type piTerminalFailure struct {
	cause           ports.FailureCause
	provider, model string
}

func (e *piTerminalFailure) Error() string { return "Pi terminal failure: " + string(e.cause) }

func piFailureFromMessage(msg object) *piTerminalFailure {
	provider, model := field[string](msg, "provider"), field[string](msg, "model")
	diagnostic := field[string](msg, "errorMessage")
	if len(diagnostic) > 16*1024 {
		return nil
	}
	var cause ports.FailureCause
	switch {
	case strings.HasPrefix(diagnostic, provider+" API error (404): "):
		body, err := decode([]byte(strings.TrimPrefix(diagnostic, provider+" API error (404): ")))
		if err != nil {
			return nil
		}
		if field[string](body, "code") != "model_not_found" &&
			(provider != "magpie" || model == "" || !strings.HasPrefix(field[string](body, "message"), "magpie knows no model \""+model+"\"")) {
			return nil
		}
		cause = ports.FailureModelNotFound
	case strings.HasPrefix(diagnostic, provider+" API error (502): "):
		cause = ports.FailureUpstream502
	case diagnostic == "Connection error.: Client network socket disconnected before secure TLS connection was established (ECONNRESET)":
		cause = ports.FailureTLSReset
	default:
		return nil
	}
	return &piTerminalFailure{cause: cause, provider: provider, model: model}
}
