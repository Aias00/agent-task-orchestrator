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

// ParticipantProof contains references to trusted host witnesses only. Subject
// is the canonical account across aliases in one comparable identity domain.
type ParticipantProof struct {
	ParticipantSlot
	Domain, Issuer, Subject   string
	Binding, Evidence, Policy SHA256
	Site                      ExecutionSite
	Repository                RepoKey
	Principal                 PrincipalID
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

// ParticipantResolver is a host authority. History enumerates the complete
// dispatch lineage including partial reviews and the producers of references.
// Launch resolves a pinned provider configuration, never a model/display name.
type ParticipantResolver interface {
	History(context.Context, TaskBinding, SHA256) ([]Participation, SHA256, error)
	Witness(context.Context, Participation) (ParticipantProof, error)
	Launch(context.Context, TaskBinding, ParticipantSlot) (ParticipantProof, error)
	CheckPlacement(context.Context, Caller, TaskBinding, FrozenSpec, ParticipantProof) (SHA256, error)
}
