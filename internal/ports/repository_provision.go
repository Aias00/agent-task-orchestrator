package ports

const OpRepositoryProvision Operation = "repository_provision"

type RepositoryProvision struct {
	Node   NodeID
	Remote string
	Key    RequestKey
}

type ManagedRepository struct {
	Owner  PrincipalID `json:"owner"`
	Alias  RepoAlias   `json:"alias"`
	Remote string      `json:"remote"`
}

type RepositoryRegistration struct {
	Node  NodeBinding `json:"node"`
	Alias RepoAlias   `json:"alias"`
}
