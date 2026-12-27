package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
)

func decodeArguments(raw map[string]any, dst any) bool {
	doc, err := json.Marshal(raw)
	if err != nil || len(doc) > 2<<20 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(doc))
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil
}

func result[T any](value T, err error) envelope.Result {
	if err != nil {
		return envelope.FromError(err)
	}
	return envelope.OK(value)
}

func (g *Gateway) callAutomation(ctx context.Context, c ports.Caller, op ports.Operation, args map[string]any) envelope.Result {
	a := g.Backend.Automation
	if a == nil {
		return envelope.Fail(ports.ErrNotFound, "", nil)
	}
	if !allowsPrincipal(ctx, c, true, op) {
		return envelope.Fail(ports.ErrForbidden, "", nil)
	}
	meta, _ := catalog.Metadata(op)
	if meta.Mutation && ingress.Unavailable(ctx) {
		return envelope.Fail(ports.ErrBusy, "", nil)
	}
	bad := envelope.Fail(ports.ErrUsage, "", nil)
	switch op {
	case catalog.OpTriggerList:
		var q struct {
			Project ports.ProjectID `json:"project_id"`
			Cursor  string          `json:"cursor"`
		}
		if !decodeArguments(args, &q) || !contract.ValidID(string(q.Project), "project") {
			return bad
		}
		return result(a.TriggerRules(ctx, c, q.Project, q.Cursor))
	case catalog.OpTriggerGet, catalog.OpTriggerReceipts:
		var q struct {
			Project ports.ProjectID `json:"project_id"`
			Rule    string          `json:"rule_id"`
			Version any             `json:"version"`
		}
		if !decodeArguments(args, &q) {
			return bad
		}
		if op == catalog.OpTriggerReceipts {
			if q.Version != nil {
				return bad
			}
			return result(a.TriggerReceipts(ctx, c, q.Project, q.Rule))
		}
		version := int64(0)
		switch v := q.Version.(type) {
		case nil:
		case string:
			var err error
			version, err = strconv.ParseInt(v, 10, 64)
			if err != nil || version < 1 {
				return bad
			}
		case float64:
			version = int64(v)
			if version < 1 || float64(version) != v {
				return bad
			}
		default:
			return bad
		}
		return result(a.GetTriggerRule(ctx, c, q.Project, q.Rule, version))
	case catalog.OpTriggerReconcile:
		var q struct {
			Project ports.ProjectID  `json:"project_id"`
			Rule    string           `json:"rule_id"`
			ID      ports.RequestKey `json:"receipt_id"`
			Key     ports.RequestKey `json:"request_id"`
		}
		if !decodeArguments(args, &q) || !contract.ValidRequestKey(string(q.ID)) ||
			!contract.ValidID(string(q.Project), "project") || !contract.ValidAlias(q.Rule) ||
			!contract.ValidRequestKey(string(q.Key)) {
			return bad
		}
		return result(a.ReconcileTrigger(ctx, c, q.Project, q.Rule, q.ID))
	case catalog.OpVCSSettle:
		var q struct {
			ID  ports.RequestKey `json:"receipt_id"`
			Key ports.RequestKey `json:"request_id"`
			ports.ExternalDelivery
		}
		if !decodeArguments(args, &q) {
			return bad
		}
		return result(a.SettleHistoricalVCS(ctx, c, q.ID, q.Key, q.ExternalDelivery))
	case catalog.OpVCSReconcile:
		var q struct {
			ID ports.RequestKey `json:"receipt_id"`
		}
		if !decodeArguments(args, &q) || q.ID == "" {
			return bad
		}
		return result(a.ReconcileVCS(ctx, c, q.ID))
	case catalog.OpWakeupInbox:
		if len(args) != 0 {
			return bad
		}
		return result(a.WakeupInbox(ctx, c))
	case catalog.OpTaskVCS:
		var q struct {
			Root ports.TaskID `json:"task_id"`
		}
		if !decodeArguments(args, &q) {
			return bad
		}
		return result(a.TaskVCS(ctx, c, q.Root))
	case catalog.OpVCSTimeline:
		var q struct {
			Issue ports.IssueID `json:"issue_id"`
		}
		if !decodeArguments(args, &q) {
			return bad
		}
		return result(a.IssueVCS(ctx, c, q.Issue))
	}
	return bad
}
