package contract

import (
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type errorDescription struct {
	exit    int
	message string
}

var errorDescriptions = map[ports.ErrorCode]errorDescription{
	ports.ErrUsage:                       {2, "Invalid command arguments."},
	ports.ErrInvalidID:                   {2, "Invalid identifier."},
	ports.ErrInvalidRepo:                 {2, "The repository binding is invalid."},
	ports.ErrInvalidJSON:                 {2, "Invalid JSON document."},
	ports.ErrUnsupportedVersion:          {2, "Unsupported schema version."},
	ports.ErrInvalidSpec:                 {2, "Invalid task specification."},
	ports.ErrInvalidEvidence:             {2, "Invalid evidence."},
	ports.ErrUnsupportedCapability:       {2, "The requested capability is unavailable."},
	ports.ErrInvalidServerConfig:         {2, "Invalid server configuration or missing token environment variable."},
	ports.ErrBodyTooLarge:                {2, "The request body exceeds the configured limit."},
	ports.ErrMethodNotAllowed:            {2, "The HTTP method is not allowed."},
	ports.ErrNotFound:                    {3, "The requested record is unavailable."},
	ports.ErrForbidden:                   {3, "The operation is not permitted."},
	ports.ErrAuthRequired:                {3, "A valid bearer credential is required."},
	ports.ErrLegacyTaskState:             {4, "This record belongs to a retired orchestration format."},
	ports.ErrTaskIDCollision:             {4, "A task identity is ambiguous."},
	ports.ErrParentTaskControl:           {4, "Use the parent task and select a child task where required."},
	ports.ErrTaskControlUnsupported:      {4, "The parent task's frozen contract does not support this operation."},
	ports.ErrClusterTaskConfigRequired:   {4, "Use the configured cluster task entrypoint for this task."},
	ports.ErrClusterSchemaMismatch:       {4, "Initialize or migrate the cluster schema explicitly with the matching release."},
	ports.ErrLocalSchemaMismatch:         {4, "Migrate the local task schema explicitly with the matching release."},
	ports.ErrClusterUnavailable:          {4, "Shared authority is unavailable; new dispatch is closed."},
	ports.ErrLeaseLost:                   {4, "The task lease or fencing epoch is no longer valid."},
	ports.ErrNodeUnavailable:             {4, "The configured execution node is unavailable; execution may continue."},
	ports.ErrNodeProtocolError:           {4, "The execution node reply did not satisfy the RPC protocol."},
	ports.ErrNodeTimeout:                 {4, "The execution node request timed out. Execution may continue."},
	ports.ErrNodeAuthRequired:            {4, "The execution node rejected the controller credential."},
	ports.ErrNodeIdentityMismatch:        {4, "The response does not match the configured cluster and node identity."},
	ports.ErrNodeCapacity:                {4, "The selected node has no verified free capacity."},
	ports.ErrBaseCommitUnavailable:       {4, "The fixed base commit is not available in the node repository."},
	ports.ErrArtifactTooLarge:            {4, "The complete artifact exceeds the export limit."},
	ports.ErrRuntimeHandoverIncompatible: {4, "The live process did not report a compatible runtime and startup identity."},
	ports.ErrRuntimeDraining:             {4, "Maintenance drain blocks new execution admission."},
	ports.ErrExecutionUnknown:            {4, "A submitted worker request has no verified outcome."},
	ports.ErrInputDeliveryUnknown:        {4, "Live input may have reached its turn. Reconcile delivery before replay."},
	ports.ErrCodexAppUnsupported:         {4, "The Codex app-server failed its protocol or sandbox preflight."},
	ports.ErrBusy:                        {4, "The record is busy or its state changed concurrently."},
	ports.ErrNotResumable:                {4, "The task cannot resume."},
	ports.ErrStopped:                     {4, "The run was stopped."},
	ports.ErrStaleRequest:                {4, "The request is stale."},
	ports.ErrBindingChanged:              {4, "The repository or worktree binding changed."},
	ports.ErrDecisionConflict:            {4, "A different decision is already recorded."},
	ports.ErrProductChanged:              {4, "The bound product changed."},
	ports.ErrGuardrailViolation:          {4, "The product violated a declared specification guardrail."},
	ports.ErrInputPending:                {4, "The current run did not cover the latest input. Resume the task when execution is verified idle."},
	ports.ErrInputTaskCompleted:          {4, "This task has a completed result. Submit a new task for further input."},
	ports.ErrInputRebuildRequired:        {4, "Explicitly resume the child to rebuild its generation before appending input."},
	ports.ErrInputLimit:                  {4, "This task reached its input limit. Submit a new task for additional material."},
	ports.ErrChecksRequired:              {4, "Current independent checks are required."},
	ports.ErrVerificationEnvironment:     {4, "The execution host could not run independent checks."},
	ports.ErrHostCheckCapabilityMissing:  {4, "An authorized execution host needs a current successful loopback bind and connect probe."},
	ports.ErrHostCheckHandoffPending:     {4, "The original task is waiting for its host check receipt and authorized continuation."},
	ports.ErrHostFinalizationPending:     {4, "The verified product is waiting for host Git finalization."},
	ports.ErrHostGitScopeUnsupported:     {4, "Host Git finalization is available for standalone tasks only."},
	ports.ErrHostGitConflict:             {4, "The task ref differs from the frozen base and the verified candidate."},
	ports.ErrLandingRepairRequired:       {4, "The Git target moved or conflicts with the verified candidate. A fresh checked product is required."},
	ports.ErrLandingRepairBlocked:        {4, "The landing conflict requires operator review."},
	ports.ErrHostPushFailed:              {4, "The target branch landed locally. The push to origin was unsuccessful."},
	ports.ErrHostGitFailed:               {4, "Host Git finalization could not publish the verified product."},
	ports.ErrProviderExecutableMismatch:  {4, "The executable belongs to a different provider."},
	ports.ErrProviderProbeFailed:         {4, "The provider executable probe failed."},
	ports.ErrProviderProbeTimeout:        {4, "The provider executable probe timed out."},
	ports.ErrLaunchFailed:                {4, "The run failed to start."},
	ports.ErrWorktreeStorageUnavailable:  {4, "Configured worktree storage is unavailable."},
	ports.ErrCleanupBlocked:              {4, "Execution cleanup could not be verified."},
	ports.ErrACPXDeliveryUnknown:         {4, "An ACP review prompt may have been sent. Its outcome is unresolved."},
	ports.ErrRequestConflict:             {4, "The request key was already used with different arguments."},
	ports.ErrRequestUnresolved:           {4, "The operation is in flight or its outcome is uncertain. Inspect task state; do not blindly replay with a new key."},
	ports.ErrStateCorrupt:                {5, "A trusted record could not be verified."},
	ports.ErrInternal:                    {5, "The operation could not be completed."},
}

func Error(code ports.ErrorCode, task *ports.TaskID) *ports.APIError {
	return ErrorDetail(code, task, "")
}

// ErrorDetail takes a caller-provided public message. Keep raw process output,
// database errors and filesystem paths out of this field.
func ErrorDetail(code ports.ErrorCode, task *ports.TaskID, detail string) *ports.APIError {
	code = SafeErrorCode(code)
	d := errorDescriptions[code]
	if d.exit == 3 || task == nil || !ValidID(string(*task), "task") {
		task = nil
	}
	if detail == "" {
		detail = d.message
	}
	return &ports.APIError{Code: code, Message: detail, TaskID: task}
}

// SafeErrorCode bounds public classifications to the contract's error table.
func SafeErrorCode(code ports.ErrorCode) ports.ErrorCode {
	if _, ok := errorDescriptions[code]; ok {
		return code
	}
	return ports.ErrInternal
}

func PublicError(err error) *ports.APIError {
	var api *ports.APIError
	if errors.As(err, &api) && api != nil {
		return ErrorDetail(api.Code, api.TaskID, api.Message)
	}
	return Error(ports.ErrInternal, nil)
}

func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	return errorDescriptions[PublicError(err).Code].exit
}

func HTTPStatus(err error) int {
	if err == nil {
		return 200
	}
	code := PublicError(err).Code
	switch code {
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
	}
	return [...]int{0, 0, 400, 403, 409, 500}[errorDescriptions[code].exit]
}

func Result[T any](data T, err error) ports.Envelope[T] {
	if err != nil {
		return ports.Envelope[T]{SchemaVersion: ports.EnvelopeVersion, Error: PublicError(err)}
	}
	return ports.Envelope[T]{SchemaVersion: ports.EnvelopeVersion, OK: true, Data: &data}
}
