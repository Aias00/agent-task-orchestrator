package ports

// PolicyAction identifies a host-controlled operation that can be gated.
type PolicyAction string

const (
	PolicyTaskAdmission  PolicyAction = "task_admission"
	PolicyHostCheck      PolicyAction = "host_check"
	PolicyGitPublication PolicyAction = "git_publication"
)

type PolicyDecision string

const (
	PolicyAllow PolicyDecision = "ALLOW"
	PolicyDeny  PolicyDecision = "DENY"
	PolicyAsk   PolicyDecision = "ASK"
)
