package envelope

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

// exitClass mirrors ato/spec.py ERRORS grouping (2 usage, 3 permission, 4 conflict, 5 internal).
func exitClass(code ports.ErrorCode) int {
	switch code {
	case ports.ErrUsage, ports.ErrInvalidID, ports.ErrInvalidRepo, ports.ErrInvalidJSON,
		ports.ErrUnsupportedVersion, ports.ErrInvalidSpec, ports.ErrInvalidEvidence,
		ports.ErrUnsupportedCapability, ports.ErrInvalidServerConfig, ports.ErrBodyTooLarge,
		ports.ErrMethodNotAllowed:
		return 2
	case ports.ErrNotFound, ports.ErrForbidden, ports.ErrAuthRequired:
		return 3
	case ports.ErrLegacyTaskState, ports.ErrTaskIDCollision, ports.ErrParentTaskControl,
		ports.ErrTaskControlUnsupported, ports.ErrClusterTaskConfigRequired, ports.ErrClusterSchemaMismatch,
		ports.ErrLocalSchemaMismatch, ports.ErrClusterUnavailable, ports.ErrLeaseLost,
		ports.ErrNodeUnavailable, ports.ErrNodeProtocolError, ports.ErrNodeTimeout, ports.ErrNodeAuthRequired,
		ports.ErrNodeIdentityMismatch, ports.ErrNodeCapacity, ports.ErrBaseCommitUnavailable, ports.ErrWorktreeStorageUnavailable,
		ports.ErrArtifactTooLarge, ports.ErrRuntimeHandoverIncompatible, ports.ErrRuntimeDraining,
		ports.ErrExecutionUnknown, ports.ErrInputDeliveryUnknown, ports.ErrCodexAppUnsupported,
		ports.ErrBusy, ports.ErrNotResumable, ports.ErrStopped, ports.ErrStaleRequest,
		ports.ErrBindingChanged, ports.ErrDecisionConflict, ports.ErrProductChanged,
		ports.ErrGuardrailViolation, ports.ErrInputPending, ports.ErrInputTaskCompleted,
		ports.ErrInputRebuildRequired, ports.ErrInputLimit, ports.ErrChecksRequired,
		ports.ErrHostFinalizationPending, ports.ErrHostGitScopeUnsupported, ports.ErrHostGitConflict, ports.ErrHostPushFailed,
		ports.ErrHostGitFailed, ports.ErrLaunchFailed, ports.ErrCleanupBlocked,
		ports.ErrACPXDeliveryUnknown, ports.ErrRequestConflict, ports.ErrRequestUnresolved:
		return 4
	default:
		return 5
	}
}

// ExitCode returns the CLI exit code for an error code.
func ExitCode(code ports.ErrorCode) int {
	return exitClass(code)
}

// HTTPStatus maps an envelope to an HTTP status line.
func HTTPStatus(r Result) int {
	if r.OK {
		return 200
	}
	if r.Error == nil {
		return 500
	}
	switch r.Error.Code {
	case ports.ErrAuthRequired:
		return 401
	case ports.ErrForbidden:
		return 403
	case ports.ErrNotFound:
		return 404
	case ports.ErrMethodNotAllowed:
		return 405
	case ports.ErrBodyTooLarge:
		return 413
	default:
		switch exitClass(r.Error.Code) {
		case 2:
			return 400
		case 3:
			return 403
		case 4:
			return 409
		default:
			return 500
		}
	}
}

// DefaultMessage returns the stable public message for a code when none is supplied.
func DefaultMessage(code ports.ErrorCode) string {
	msgs := map[ports.ErrorCode]string{
		ports.ErrUsage:                 "Invalid command arguments.",
		ports.ErrInvalidID:             "Invalid identifier.",
		ports.ErrInvalidRepo:           "The repository binding is invalid.",
		ports.ErrInvalidJSON:           "Invalid JSON document.",
		ports.ErrUnsupportedVersion:    "Unsupported schema version.",
		ports.ErrInvalidSpec:           "Invalid task specification.",
		ports.ErrInvalidEvidence:       "Invalid evidence.",
		ports.ErrUnsupportedCapability: "The requested capability is unavailable.",
		ports.ErrInvalidServerConfig:   "Invalid server configuration or missing token environment variable.",
		ports.ErrBodyTooLarge:          "The request body exceeds the configured limit.",
		ports.ErrMethodNotAllowed:      "The HTTP method is not allowed.",
		ports.ErrNotFound:              "The requested record is unavailable.",
		ports.ErrForbidden:             "The operation is not permitted.",
		ports.ErrAuthRequired:          "A valid bearer credential is required.",
		ports.ErrInternal:              "The operation could not be completed.",
		ports.ErrStateCorrupt:          "A trusted record could not be verified.",
		ports.ErrRequestConflict:       "The request key was already used with different arguments.",
		ports.ErrRequestUnresolved:     "The operation is in flight or its outcome is uncertain. Inspect task state; do not blindly replay with a new key.",
	}
	if msg, ok := msgs[code]; ok {
		return msg
	}
	return "The operation could not be completed."
}

// SafeCode bounds diagnostic reasons to the transport's recognized taxonomy.
func SafeCode(code ports.ErrorCode) ports.ErrorCode {
	if exitClass(code) != 5 || code == ports.ErrStateCorrupt {
		return code
	}
	return ports.ErrInternal
}
