package record

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type ClusterNodeConfig struct {
	Capacity     int               `json:"capacity"`
	Repositories []ports.RepoAlias `json:"repositories"`
	TokenSHA     ports.SHA256      `json:"token_sha256"`
}

// PrincipalPolicy is the public permission portion of the deployment policy.
// The caller pins the policy revision and repository binding in its transaction.
type PrincipalPolicy struct {
	Scopes      []ports.Scope  `json:"scopes"`
	Codex       []ports.SHA256 `json:"codex_target_sha256"`
	ToolProfile string         `json:"tool_profile"`
}

func (p PrincipalPolicy) CheckCommand(kind ports.CommandKind) error {
	if !p.allows(contract.CommandScope(kind)) || !contract.ToolProfileAllows(p.ToolProfile, ports.Operation(kind)) {
		return Error(ports.ErrForbidden)
	}
	return nil
}

func PolicyPrincipal(doc ports.JSONDocument, actor ports.PrincipalID) PrincipalPolicy {
	var policy struct {
		Principals map[ports.PrincipalID]PrincipalPolicy `json:"principals"`
	}
	if actor == "" || json.Unmarshal(doc, &policy) != nil {
		return PrincipalPolicy{}
	}
	return policy.Principals[actor]
}

func (p PrincipalPolicy) allows(scope ports.Scope) bool {
	return scope != "" && slices.Contains(p.Scopes, scope)
}

func (p PrincipalPolicy) OriginRegistered(target *string, kind ports.NoticeKind) bool {
	if target == nil || *target == "" || kind == ports.NoticeParentInput && !p.allows(ports.ScopeHuman) {
		return false
	}
	return p.allows(ports.ScopeRead) && contract.ToolProfileAllows(p.ToolProfile, ports.OpBoardNotificationRoute) &&
		slices.Contains(p.Codex, contract.SHA256([]byte(strings.ToLower(*target))))
}

// Reconciliation and STOP have their own fences. They must remain possible
// even when the original actor may no longer issue a new operation.
func RequiresDecisionGrant(kind ports.CommandKind) bool {
	switch kind {
	case ports.CommandAnswer, ports.CommandAccept, ports.CommandRecover, ports.CommandResume, ports.CommandResolve, ports.CommandRecheck:
		return true
	default:
		return false
	}
}

// ReloadablePolicy compares every pinned field, including fields introduced
// by newer controllers. Only private target enrollments and operation
// profiles may change without rebinding repositories or draining workers.
func ReloadablePolicy(previous, next ports.JSONDocument) error {
	binding := func(raw ports.JSONDocument) ([]byte, error) {
		doc, err := contract.ParseObject(raw, ports.ErrInvalidServerConfig)
		if err != nil {
			return nil, err
		}
		principals, _ := doc["principals"].(map[string]any)
		for _, v := range principals {
			p, ok := v.(map[string]any)
			if !ok {
				return nil, Error(ports.ErrInvalidServerConfig)
			}
			delete(p, "codex_target_sha256")
			delete(p, "tool_profile")
		}
		return contract.Encode(doc)
	}
	old, err := binding(previous)
	if err != nil {
		return err
	}
	current, err := binding(next)
	if err != nil || !bytes.Equal(old, current) {
		return Error(ports.ErrBindingChanged)
	}
	return nil
}
