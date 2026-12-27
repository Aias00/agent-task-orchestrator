package contract

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

// ActionPolicy is compiled from operator settings. Its zero value allows
// registered actions and preserves the built-in authorization checks.
type ActionPolicy struct {
	decisions map[ports.PolicyAction]ports.PolicyDecision
}

func knownPolicyAction(action ports.PolicyAction) bool {
	switch action {
	case ports.PolicyTaskAdmission, ports.PolicyHostCheck, ports.PolicyGitPublication:
		return true
	default:
		return false
	}
}

func ParseActionPolicy(raw ports.JSONDocument) (ActionPolicy, error) {
	if raw == nil {
		return ActionPolicy{}, nil
	}
	bad := Error(ports.ErrInvalidServerConfig, nil)
	if len(raw) > 2048 {
		return ActionPolicy{}, bad
	}
	obj, err := parseObject(raw, ports.ErrInvalidServerConfig)
	if err != nil || !hasFields(obj, []string{"version", "actions"}, nil) || !versionOne(obj["version"]) {
		return ActionPolicy{}, bad
	}
	actions, ok := obj["actions"].(object)
	if !ok || len(actions) > 3 {
		return ActionPolicy{}, bad
	}
	policy := ActionPolicy{decisions: make(map[ports.PolicyAction]ports.PolicyDecision, len(actions))}
	for name, rawDecision := range actions {
		action := ports.PolicyAction(name)
		decision, _ := rawDecision.(string)
		switch ports.PolicyDecision(decision) {
		case ports.PolicyAllow, ports.PolicyDeny, ports.PolicyAsk:
			if knownPolicyAction(action) {
				policy.decisions[action] = ports.PolicyDecision(decision)
				continue
			}
		}
		return ActionPolicy{}, bad
	}
	return policy, nil
}

func (p ActionPolicy) Decide(action ports.PolicyAction) ports.PolicyDecision {
	if !knownPolicyAction(action) {
		return ports.PolicyDeny
	}
	if decision, ok := p.decisions[action]; ok {
		return decision
	}
	return ports.PolicyAllow
}

func (p ActionPolicy) Require(action ports.PolicyAction, task *ports.TaskID) error {
	switch p.Decide(action) {
	case ports.PolicyAllow:
		return nil
	case ports.PolicyAsk:
		return ErrorDetail(ports.ErrForbidden, task, "Operator approval is required for "+string(action)+".")
	default:
		if !knownPolicyAction(action) {
			return Error(ports.ErrForbidden, task)
		}
		return ErrorDetail(ports.ErrForbidden, task, "Action policy denies "+string(action)+".")
	}
}
