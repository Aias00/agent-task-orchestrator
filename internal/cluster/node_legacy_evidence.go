package cluster

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func (n *Node) legacyMemberEvidence(ctx context.Context, ex ports.ChildExecution, payload map[string]any) (any, error) {
	operation, opOK := payload["operation"].(string)
	input, argsOK := payload["arguments"].(map[string]any)
	id := ex.Child.Task.ID
	if len(payload) != 2 || !opOK || !argsOK {
		return nil, contract.Error(ports.ErrUsage, &id)
	}
	op := ports.Operation(operation)
	args := make(map[string]any, len(input)+2)
	for k, value := range input {
		if k == "task_id" {
			supplied, ok := value.(string)
			if !ok || (supplied != string(id) && supplied != string(ex.Parent)) {
				return nil, contract.Error(ports.ErrForbidden, &id)
			}
			continue
		}
		if k == "child_task_id" {
			return nil, contract.Error(ports.ErrUsage, &id)
		}
		args[k] = value
	}
	args["task_id"] = string(id)
	switch operation {
	case "execution":
		op = ports.OpStatus
	case "runtime", "usage", "incidents":
		op = ports.OpEvidence
		args["section"] = operation
	case "inbox", "diff", "trace", "reviews":
	default:
		return nil, contract.Error(ports.ErrUsage, &id)
	}
	args, err := validate.Arguments(op, args)
	if err != nil {
		return nil, err
	}
	if q := validate.TimelineQuery(args); op == ports.OpTrace && q != nil {
		return n.legacyMemberTimeline(ctx, ex, q, args)
	}
	if ex.Manifest.Base == "" {
		return map[string]any{"requests": []any{}, "count": 0}, nil
	}
	report, err := n.Parent.Backend.QueryChild(ctx, ex)
	if err != nil {
		return nil, err
	}
	if report.Run == nil {
		if op == ports.OpInbox {
			return map[string]any{"requests": []any{}, "count": 0}, nil
		}
		return nil, contract.Error(ports.ErrNotFound, &id)
	}
	run := report.Run.Binding.RunID
	projector := presentation.New()
	withIdentity := func(doc map[string]any) (json.RawMessage, error) {
		doc["task_id"], doc["parent_task_id"], doc["child_key"] = id, ex.Parent, ex.Child.Task.ChildName
		encoded, err := contract.Encode(doc)
		if err != nil {
			return nil, err
		}
		return publicLegacyWorkflowDocument(encoded, ex.Frozen.Repo)
	}
	if op == ports.OpInbox {
		open := "open"
		rows, err := n.Parent.Backend.Store.Questions(ctx, &id, &open)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			if row.RunID != nil && *row.RunID != run {
				continue
			}
			item := presentation.InboxRow(row)
			item["parent_task_id"], item["child_key"], item["run_id"] = ex.Parent, ex.Child.Task.ChildName, run
			items = append(items, item)
		}
		return map[string]any{"requests": items, "count": len(items)}, nil
	}

	target := ports.TaskTarget{TaskID: id}
	req := ports.NodeEvidenceRequest{TaskID: id, Operation: op, LegacyWorkflow: true}
	var page ports.InputPage
	if cursor, ok := args["cursor"].(int64); ok {
		page.Cursor = &cursor
	}
	if limit, ok := args["limit"].(int64); ok {
		size := int(limit)
		page.Limit = &size
	}
	switch op {
	case ports.OpStatus:
		history, _ := args["check_history"].(bool)
		req.Status = &ports.StatusRequest{Target: target, CheckHistory: history, IncludeRecovery: true}
	case ports.OpDiff:
		stat, _ := args["stat"].(bool)
		req.Diff = &ports.DiffRequest{Target: target, Stat: stat}
	case ports.OpTrace:
		req.Trace = &ports.TraceRequest{Target: target, Limit: page.Limit}
		if page.Cursor != nil {
			cursor := ports.EventID(*page.Cursor)
			req.Trace.Cursor = &cursor
		}
	case ports.OpReviews:
		r := ports.ReviewsRequest{Target: target, Page: page}
		if key, ok := args["group_id"].(int64); ok {
			r.GroupID = &key
		}
		if key, ok := args["review_id"].(int64); ok {
			r.ReviewID = &key
		}
		if key, ok := args["member_id"].(string); ok {
			r.MemberID = &key
		}
		if key, ok := args["section"].(string); ok {
			section := ports.ReviewSection(key)
			r.Section = &section
		}
		req.Reviews = &r
	case ports.OpEvidence:
		section := ports.EvidenceSection(operation)
		req.Evidence = &ports.EvidenceRequest{Target: target, Section: &section, Cursor: page.Cursor, Limit: page.Limit}
	}
	evidence, err := n.Parent.Runtime.ReadMemberEvidence(ctx, ex, req)
	if err != nil {
		return nil, err
	}
	switch {
	case evidence.Status != nil:
		if evidence.Status.Run == nil || evidence.Status.Run.Binding.RunID != run {
			return nil, contract.Error(ports.ErrBindingChanged, &id)
		}
		wire, err := withIdentity(projector.Status(*evidence.Status))
		if err != nil {
			return nil, err
		}
		var result map[string]json.RawMessage
		if err := json.Unmarshal(wire, &result); err != nil {
			return nil, err
		}
		var history []json.RawMessage
		if json.Unmarshal(result["run_history"], &history) == nil && len(history) > 20 {
			result["run_history"], err = contract.Encode(history[len(history)-20:])
			if err != nil {
				return nil, err
			}
		}
		if recovery := boundNodeRecovery(evidence.Status, id, run, evidence.Status.Run.Binding.Task.Generation); recovery != nil {
			result["recovery"], err = contract.Encode(recovery)
		}
		return result, err
	case evidence.Diff != nil:
		return withIdentity(presentation.LegacyWorkflowDiff(*evidence.Diff, id, req.Diff.Stat))
	case evidence.Trace != nil:
		return withIdentity(projector.TraceForTask(*evidence.Trace, id))
	case evidence.Reviews != nil && req.Reviews != nil:
		return withIdentity(presentation.LegacyNodeReviews(*evidence.Reviews, *req.Reviews, id))
	case evidence.Evidence != nil:
		return withIdentity(projector.Evidence(*evidence.Evidence))
	default:
		return nil, contract.Error(ports.ErrInvalidEvidence, &id)
	}
}

var legacyWorkflowSecret = regexp.MustCompile(`(?i)(bearer[ \t]+|(?:api[_-]?key|token|password|secret)[ \t]*[:=][ \t]*)[^\s,;]+`)
var legacyWorkflowHostPath = regexp.MustCompile(`(?:file://)?/(?:Users|home|private|tmp|var|opt|mnt|root|Volumes|etc)/[^\s"'<>]+`)

func publicLegacyWorkflowDocument(doc ports.JSONDocument, repo ports.Repository) (ports.JSONDocument, error) {
	home, _ := os.UserHomeDir()
	paths := []string{home, os.Getenv("ATO_HOME"), os.Getenv("CODEX_HOME"), repo.Root, string(repo.Key)}
	slices.SortFunc(paths, func(a, b string) int { return len(b) - len(a) })
	env := os.Environ()
	var explicit []string
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if (strings.HasPrefix(key, "ATO_CLUSTER_") || strings.HasPrefix(key, "ATO_SERVER_") || key == "PGPASSWORD") && len(value) >= 8 {
			explicit = append(explicit, value)
		}
	}
	secrets := provider.Secrets(env, explicit)
	var data any
	decoder := json.NewDecoder(strings.NewReader(string(publicDocument(doc))))
	decoder.UseNumber()
	if err := decoder.Decode(&data); err != nil {
		return nil, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	var scrub func(any) any
	scrub = func(value any) any {
		switch value := value.(type) {
		case string:
			value = string(provider.Redact([]byte(value), secrets))
			for _, path := range paths {
				if filepath.IsAbs(path) && path != "/" {
					value = strings.ReplaceAll(value, "file://"+path, "[host-path]")
					value = strings.ReplaceAll(value, path, "[host-path]")
				}
			}
			value = legacyWorkflowHostPath.ReplaceAllString(value, "[host-path]")
			return legacyWorkflowSecret.ReplaceAllString(value, "${1}[redacted]")
		case map[string]any:
			for key, item := range value {
				value[key] = scrub(item)
			}
		case []any:
			for i, item := range value {
				value[i] = scrub(item)
			}
		}
		return value
	}
	return contract.Encode(scrub(data))
}
