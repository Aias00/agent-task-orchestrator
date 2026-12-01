// Package envelope maps ATO results and errors across CLI, REST, MCP, and node RPC.
package envelope

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// Result is the v1 transport envelope shared by every surface.
type Result struct {
	IngressState  string          `json:"ingress_state,omitempty"`
	IngressID     string          `json:"ingress_id,omitempty"`
	SchemaVersion int             `json:"schema_version"`
	OK            bool            `json:"ok"`
	Data          json.RawMessage `json:"data"`
	Error         *ports.APIError `json:"error"`
}

// OK wraps successful data as JSON for the envelope.
func OK(data any) Result {
	raw, err := json.Marshal(data)
	if err != nil {
		return Fail(ports.ErrInternal, "", nil)
	}
	return Result{SchemaVersion: ports.EnvelopeVersion, OK: true, Data: raw, Error: nil}
}

// OKBytes preserves pre-encoded JSON documents.
func OKBytes(data json.RawMessage) Result {
	if len(data) == 0 {
		data = json.RawMessage("null")
	}
	return Result{SchemaVersion: ports.EnvelopeVersion, OK: true, Data: data, Error: nil}
}

// Fail builds a failure envelope. Task ID is redacted when omitted.
func Fail(code ports.ErrorCode, message string, taskID *ports.TaskID) Result {
	if message == "" {
		message = DefaultMessage(code)
	}
	api := &ports.APIError{Code: code, Message: message, TaskID: taskID}
	if exitClass(code) == 3 {
		api.TaskID = nil
	}
	return Result{SchemaVersion: ports.EnvelopeVersion, OK: false, Data: json.RawMessage("null"), Error: api}
}

// FromError maps a returned error to an envelope.
func FromError(err error) Result {
	if err == nil {
		return Fail(ports.ErrInternal, "", nil)
	}
	var api *ports.APIError
	if e, ok := err.(*ports.APIError); ok {
		api = e
	} else {
		api = &ports.APIError{Code: ports.ErrInternal, Message: DefaultMessage(ports.ErrInternal)}
	}
	return Fail(api.Code, api.Message, api.TaskID)
}
