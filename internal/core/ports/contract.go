package ports

import "context"

type SpecNormalization struct {
	Source     SpecSource
	Repository Repository
}

type ContractCodec interface {
	StrictObject([]byte, ErrorCode) (JSONDocument, error)
	CanonicalJSON(JSONDocument) ([]byte, error)
	NormalizeTask(context.Context, SpecNormalization) (FrozenSpec, error)
	NormalizeParent(context.Context, SpecNormalization) (ParentDefinition, error)
}

type AuthorityRequest struct {
	Caller    Caller
	Operation Operation
	Task      *TaskTarget
	Repo      *RepoAlias
	Node      *NodeID
	Workspace bool
	// Execution asks for a grant bound to an existing placement. It is
	// supplied by the authority reader, never by transport arguments.
	Execution *TaskBinding `json:"-"`
}

type AuthorizedScope struct {
	Principal PrincipalID
	Scope     Scope
	Task      *TaskBinding
	Repo      *Repository
	Node      *NodeBinding
}

// Authorizer resolves scope and ownership using current policy and frozen
// placement. Transport authenticates Caller first. Effects recheck the binding
// under the appropriate transaction/fence.
type Authorizer interface {
	Authorize(context.Context, AuthorityRequest) (AuthorizedScope, error)
}

type GuestTestRequest struct {
	Worktree string
	Argv     []string
}

type GuestTest interface {
	RunGuestTest(context.Context, GuestTestRequest, ExecHooks) (ProcessResult, error)
}
