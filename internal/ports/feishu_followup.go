package ports

const OpFeishuAccess Operation = "feishu_access"

type FeishuAccess struct {
	Operator PrincipalID `json:"operator"`
	Service  PrincipalID `json:"service,omitempty"`
	Task     TaskID      `json:"task_id"`
	Node     NodeID      `json:"node,omitempty"`
	Repo     RepoAlias   `json:"repo"`
}
