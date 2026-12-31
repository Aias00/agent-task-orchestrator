package ports

import "context"

// ExecutionSite distinguishes authority, placement and the evidence database.
// Even on one node the instance that produced an event is part of its identity.
type ExecutionSite struct {
	Authority Authority
	Instance  InstanceID
	Node      NodeBinding
}

// ExecutionKey is the public execution identity, independent of run and owner.
// A generation of zero is a real child generation. Standalones carry no parent.
type ExecutionKey struct {
	Task       TaskID
	Parent     TaskID
	Child      string
	Generation Generation
}

type ExecutionLocation struct {
	Key   ExecutionKey
	Site  ExecutionSite
	Local TaskID
}

type ParticipantSlot struct {
	Role, Member string
	Config       SHA256
}

// RoleGrant binds an authorized execution slot to its configuration and site.
// Principal is the execution service's authorization principal.
type RoleGrant struct {
	ParticipantSlot
	Policy     SHA256
	Site       ExecutionSite
	Repository RepoKey
	Principal  PrincipalID
}

// Recipient selects a delivery slot even when multiple roles share a principal.
func (g RoleGrant) Recipient() string {
	if g.Member != "" {
		return g.Role + ":" + g.Member
	}
	return g.Role
}

type Participation struct {
	ParticipantSlot
	Source   ExecutionLocation
	Run      RunID
	Attempt  Attempt
	Dispatch EventID
	Phase    string
	Product  ProductID
	Input    SHA256
	Receipt  SHA256
}

// SuccessorAccess supplies dispatch evidence and current execution grants.
// History contains dispatch and receipt references, without account lookups.
type SuccessorAccess interface {
	History(context.Context, TaskBinding, SHA256) ([]Participation, SHA256, error)
	Grant(context.Context, TaskBinding, ParticipantSlot) (RoleGrant, error)
	CheckPlacement(context.Context, Caller, TaskBinding, FrozenSpec, RoleGrant) (SHA256, error)
}
