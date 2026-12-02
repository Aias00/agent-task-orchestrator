package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
)

func automationArgs(raw map[string]any, dst any) bool {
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
	a := g.Backend.Projects
	if a == nil {
		return envelope.Fail(ports.ErrNotFound, "", nil)
	}
	if c != auth.LocalCaller() {
		p, ok := auth.PrincipalFromContext(ctx)
		if !ok || p.Name != c.Principal || p.Authority != c.Authority || !p.HasScope(op) {
			return envelope.Fail(ports.ErrForbidden, "", nil)
		}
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
		if !automationArgs(args, &q) || !contract.ValidID(string(q.Project), "project") {
			return bad
		}
		return result(a.TriggerRules(ctx, c, q.Project, q.Cursor))
	case catalog.OpTriggerPut:
		var q struct {
			application.TriggerAdminRequest
			Project ports.ProjectID `json:"project_id"`
		}
		if !automationArgs(args, &q) || q.Project == "" || q.Rule.Project != "" && q.Rule.Project != q.Project {
			return bad
		}
		q.Rule.Project = q.Project
		var binding ports.SHA256
		if a.TriggerSourceCurrent != nil {
			binding = a.TriggerSourceCurrent(q.Project, q.Rule.ID, q.Rule.Source)
		}
		return result(a.PutTriggerRule(ctx, c, q.TriggerAdminRequest, binding))
	case catalog.OpTriggerGet, catalog.OpTriggerReceipts:
		var q struct {
			Project ports.ProjectID `json:"project_id"`
			Rule    string          `json:"rule_id"`
			Version any             `json:"version"`
		}
		if !automationArgs(args, &q) {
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
	case catalog.OpTriggerFire:
		var q struct {
			Project  ports.ProjectID       `json:"project_id"`
			Rule     string                `json:"rule_id"`
			Request  ports.RequestKey      `json:"request_id"`
			Delivery ports.TriggerDelivery `json:"delivery"`
		}
		if !automationArgs(args, &q) || q.Request != "" && q.Delivery.Source != "manual" ||
			q.Request != "" && q.Delivery.ID != "" && string(q.Request) != q.Delivery.ID {
			return bad
		}
		if q.Request != "" {
			q.Delivery.ID = string(q.Request)
		}
		return result(a.FireTrigger(ctx, c, q.Project, q.Rule, q.Delivery))
	case catalog.OpTriggerReconcile:
		var q struct {
			Project ports.ProjectID  `json:"project_id"`
			Rule    string           `json:"rule_id"`
			ID      ports.RequestKey `json:"receipt_id"`
			Key     ports.RequestKey `json:"request_id"`
		}
		if !automationArgs(args, &q) || !contract.ValidRequestKey(string(q.ID)) ||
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
		if !automationArgs(args, &q) {
			return bad
		}
		return result(a.SettleHistoricalVCS(ctx, c, q.ID, q.Key, q.ExternalDelivery))
	case catalog.OpVCSCreate:
		var q application.VCSWriteRequest
		if !automationArgs(args, &q) {
			return bad
		}
		return result(a.CreateVCS(ctx, c, q))
	case catalog.OpVCSBind:
		var q struct {
			Key     ports.RequestKey `json:"request_id"`
			Subject ports.VCSSubject `json:"subject"`
			Number  int64            `json:"number"`
		}
		if !automationArgs(args, &q) {
			return bad
		}
		return result(a.BindVCS(ctx, c, q.Key, q.Subject, q.Number))
	case catalog.OpVCSReconcile, catalog.OpVCSRefresh:
		var q struct {
			ID ports.RequestKey `json:"receipt_id"`
		}
		if !automationArgs(args, &q) || q.ID == "" {
			return bad
		}
		if op == catalog.OpVCSRefresh {
			return result(a.RefreshVCS(ctx, c, q.ID))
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
		if !automationArgs(args, &q) {
			return bad
		}
		return result(a.TaskVCS(ctx, c, q.Root))
	case catalog.OpVCSTimeline:
		var q struct {
			Issue ports.IssueID `json:"issue_id"`
		}
		if !automationArgs(args, &q) {
			return bad
		}
		return result(a.IssueVCS(ctx, c, q.Issue))
	}
	return bad
}
