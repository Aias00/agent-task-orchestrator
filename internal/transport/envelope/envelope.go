// Package envelope maps ATO results and errors across CLI, REST, MCP, and node RPC.
package envelope

import (
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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
	if ExitCode(code) == 3 {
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
	if !errors.As(err, &api) {
		api = &ports.APIError{Code: ports.ErrInternal, Message: DefaultMessage(ports.ErrInternal)}
	}
	out := Fail(api.Code, api.Message, api.TaskID)
	if out.Error != nil {
		out.Error.Conflict = api.Conflict
	}
	return out
}

// ExitCode returns the CLI exit code for an error code.
func ExitCode(code ports.ErrorCode) int {
	return contract.ExitCode(&ports.APIError{Code: code})
}

// HTTPStatus maps an envelope to an HTTP status line.
func HTTPStatus(r Result) int {
	if r.OK {
		return 200
	}
	if r.Error == nil {
		return 500
	}
	return contract.HTTPStatus(r.Error)
}

// DefaultMessage returns the stable public message for a code when none is supplied.
func DefaultMessage(code ports.ErrorCode) string {
	return contract.Error(code, nil).Message
}

// SafeCode bounds diagnostic reasons to the transport's recognized taxonomy.
func SafeCode(code ports.ErrorCode) ports.ErrorCode {
	return contract.SafeErrorCode(code)
}
