package mcpbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

// ToolPhase scopes MCP tool discovery within a principal's already-authorized
// tool set. Changing phase never grants additional permissions or blocks manual
// gateway-authorized calls.
type ToolPhase string

const (
	PhaseAll        ToolPhase = "all"
	PhasePlanning   ToolPhase = "planning"
	PhaseMonitoring ToolPhase = "monitoring"
	PhaseException  ToolPhase = "exception"
)

// ToolDetail controls whether tools/list returns full JSON input schemas or
// compact summaries for progressive on-demand loading.
type ToolDetail string

const (
	DetailFull    ToolDetail = "full"
	DetailSummary ToolDetail = "summary"
)

// DiscoveryOptions specifies opt-in controller-side tool discovery preferences.
type DiscoveryOptions struct {
	Phase  ToolPhase
	Role   string
	Detail ToolDetail
	Tools  []string
}

type discoveryContextKey struct{}

// WithDiscoveryOptions attaches default HTTP/controller discovery options to ctx.
func WithDiscoveryOptions(ctx context.Context, opts DiscoveryOptions) context.Context {
	return context.WithValue(ctx, discoveryContextKey{}, opts)
}

func discoveryOptionsFromHTTP(r *http.Request) DiscoveryOptions {
	q := r.URL.Query()
	first := func(queryKey, headerKey string) string {
		if v := strings.TrimSpace(q.Get(queryKey)); v != "" {
			return v
		}
		return strings.TrimSpace(r.Header.Get(headerKey))
	}
	var tools []string
	if raw := first("tools", "X-ATO-Tool-Names"); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			if s := strings.TrimSpace(item); s != "" {
				tools = append(tools, s)
			}
		}
	}
	return DiscoveryOptions{
		Phase:  ToolPhase(strings.ToLower(first("phase", "X-ATO-Tool-Phase"))),
		Role:   strings.ToLower(first("role", "X-ATO-Tool-Role")),
		Detail: ToolDetail(strings.ToLower(first("detail", "X-ATO-Tool-Detail"))),
		Tools:  tools,
	}
}

func resolveDiscoveryOptions(ctx context.Context, meta mcpsdk.Meta) (DiscoveryOptions, bool) {
	var opts DiscoveryOptions
	if base, ok := ctx.Value(discoveryContextKey{}).(DiscoveryOptions); ok {
		opts = base
	}
	if meta != nil {
		if v, ok := meta["ato_phase"].(string); ok && strings.TrimSpace(v) != "" {
			opts.Phase = ToolPhase(strings.ToLower(strings.TrimSpace(v)))
		}
		if v, ok := meta["ato_role"].(string); ok && strings.TrimSpace(v) != "" {
			opts.Role = strings.ToLower(strings.TrimSpace(v))
		}
		if v, ok := meta["ato_detail"].(string); ok && strings.TrimSpace(v) != "" {
			opts.Detail = ToolDetail(strings.ToLower(strings.TrimSpace(v)))
		}
		switch raw := meta["ato_tools"].(type) {
		case []any:
			opts.Tools = nil
			for _, item := range raw {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					opts.Tools = append(opts.Tools, strings.TrimSpace(s))
				}
			}
		case []string:
			opts.Tools = slices.Clone(raw)
		case string:
			opts.Tools = nil
			for _, item := range strings.Split(raw, ",") {
				if s := strings.TrimSpace(item); s != "" {
					opts.Tools = append(opts.Tools, s)
				}
			}
		}
	}
	active := opts.Phase != "" || opts.Role != "" || opts.Detail != "" || len(opts.Tools) > 0
	return opts, active
}

func knownRole(role string) bool {
	switch role {
	case "", "controller", "router", "operator", "reviewer":
		return true
	default:
		return false
	}
}

func knownPhase(phase ToolPhase) bool {
	switch phase {
	case "", PhaseAll, PhasePlanning, PhaseMonitoring, PhaseException:
		return true
	default:
		return false
	}
}

func operationInPhase(op ports.Operation, phase ToolPhase) bool {
	switch phase {
	case "", PhaseAll:
		return true
	case PhasePlanning:
		switch op {
		case ports.OpRepositories, ports.OpNodes, ports.OpValidate, ports.OpSubmit,
			ports.OpList, ports.OpTaskBrief, ports.OpTaskGoal,
			catalog.TemplateList, catalog.DraftList, catalog.DraftSave,
			catalog.TeamResources, catalog.TeamAgentPreview:
			return true
		default:
			return false
		}
	case PhaseMonitoring:
		switch op {
		case ports.OpList, ports.OpStatus, ports.OpActivity, ports.OpTaskSurface,
			ports.OpDiff, ports.OpReviews, ports.OpTrace, ports.OpEvidence,
			ports.OpInputList, ports.OpReceipts, ports.OpBinding,
			ports.OpArtifact, ports.OpArtifactRead,
			ports.OpTaskBrief, ports.OpTaskChanges, ports.OpTaskEvent, ports.OpTaskGoal,
			catalog.ProjectInsights, catalog.IssueInsights, catalog.TeamTaskFacts:
			return true
		default:
			return false
		}
	case PhaseException:
		switch op {
		case ports.OpInbox, ports.OpActionItems, ports.OpAnswer, ports.OpAccept,
			ports.OpDecisionReceipt, ports.OpRecover, ports.OpStop, ports.OpResume,
			ports.OpResolve, ports.OpInputAdd, ports.OpReceiptAck, ports.OpAsk,
			ports.OpRecheck, ports.OpLand, ports.OpCleanup,
			ports.OpRuntimeStatus, ports.OpRuntimeDrain,
			ports.OpStatus, ports.OpEvidence, ports.OpTrace, ports.OpReviews:
			return true
		default:
			return false
		}
	default:
		return true
	}
}

func operationInRole(op ports.Operation, role string) bool {
	switch role {
	case "", "controller", "operator":
		return true
	case "reviewer":
		switch op {
		case ports.OpList, ports.OpStatus, ports.OpActivity, ports.OpTaskSurface,
			ports.OpDiff, ports.OpReviews, ports.OpTrace, ports.OpEvidence,
			ports.OpInputList, ports.OpReceipts, ports.OpInbox, ports.OpActionItems,
			ports.OpDecisionReceipt, ports.OpTaskBrief, ports.OpTaskGoal,
			ports.OpArtifact, ports.OpArtifactRead:
			return true
		default:
			return false
		}
	case "router":
		// Router hints favor planning + monitoring views (hard auth enforcement
		// remains in auth.Principal.HasScope).
		return operationInPhase(op, PhasePlanning) || operationInPhase(op, PhaseMonitoring)
	default:
		return true
	}
}

// applyToolDiscovery filters and optionally compacts an already-authorized tool
// list without ever mutating the SDK's registered *mcpsdk.Tool pointers or
// adding any unauthorized tools.
func applyToolDiscovery(
	tools []*mcpsdk.Tool,
	toolOps map[string]ports.Operation,
	opts DiscoveryOptions,
) ([]*mcpsdk.Tool, map[string]any) {
	totalAuthorized := len(tools)
	fallback := false
	effectivePhase := opts.Phase
	effectiveRole := opts.Role
	if effectivePhase == "" {
		effectivePhase = PhaseAll
	}
	if !knownPhase(opts.Phase) || !knownRole(opts.Role) {
		fallback = true
		effectivePhase = PhaseAll
		effectiveRole = ""
	}
	effectiveDetail := opts.Detail
	if effectiveDetail != DetailSummary {
		effectiveDetail = DetailFull
	}

	requestedSet := map[string]bool{}
	for _, name := range opts.Tools {
		requestedSet[name] = true
	}

	filtered := make([]*mcpsdk.Tool, 0, len(tools))
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		if len(requestedSet) > 0 {
			if !requestedSet[tool.Name] {
				continue
			}
		} else if !fallback {
			op, ok := toolOps[tool.Name]
			if ok {
				if !operationInPhase(op, effectivePhase) || !operationInRole(op, effectiveRole) {
					continue
				}
			}
		}
		if effectiveDetail == DetailSummary {
			filtered = append(filtered, compactToolSummary(tool))
		} else {
			filtered = append(filtered, tool)
		}
	}

	meta := map[string]any{
		"phase":                  string(effectivePhase),
		"role":                   effectiveRole,
		"detail":                 string(effectiveDetail),
		"fallback":               fallback,
		"shown_tools":            len(filtered),
		"total_authorized_tools": totalAuthorized,
		"all_tools_hint":         `Pass _meta {"ato_phase":"all","ato_detail":"full"} to view the full authorized catalog.`,
	}
	return filtered, meta
}

// compactToolSummary clones a tool and replaces nested JSON schemas with a
// shallow parameter summary so progressive clients save initial context bytes.
func compactToolSummary(tool *mcpsdk.Tool) *mcpsdk.Tool {
	cp := *tool
	cp.InputSchema = summarizeInputSchema(tool.InputSchema)
	return &cp
}

func summarizeInputSchema(raw any) json.RawMessage {
	if raw == nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	summary := map[string]any{"type": "object"}
	if req, ok := doc["required"]; ok {
		summary["required"] = req
	}
	if props, ok := doc["properties"].(map[string]any); ok && len(props) > 0 {
		shallow := make(map[string]any, len(props))
		for name, val := range props {
			propType := "any"
			if m, ok := val.(map[string]any); ok {
				if t, ok := m["type"].(string); ok && t != "" {
					propType = t
				}
			}
			shallow[name] = map[string]string{"type": propType}
		}
		summary["properties"] = shallow
	}
	out, err := json.Marshal(summary)
	if err != nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	return out
}

// CatalogPayloadBytes returns the serialized JSON size of a tool catalog for
// comparing initial discovery footprint across phases and detail modes.
func CatalogPayloadBytes(tools []*mcpsdk.Tool) (int, error) {
	raw, err := json.Marshal(tools)
	if err != nil {
		return 0, err
	}
	return len(raw), nil
}
