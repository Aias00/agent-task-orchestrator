package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
)

// ChatFactory configures the optional extension before the listener opens.
type ChatFactory func(ChatConfig) (ChatRuntime, error)

type ChatConfig struct {
	Conversation  json.RawMessage
	FeishuReplies bool
	Redact        func(string) string
}

// ChatRuntime handles conversational events after provider authentication.
// Admission and scope checks are called concurrently with Run.
type ChatRuntime interface {
	ModelEnabled() bool
	Redact(string) string
	IsOperation(string) bool
	Scope(ChatMessage, ChatRoutes) (string, error)
	Admit(context.Context, ChatHost, ChatMessage, ChatRoutes, time.Time) (legacy bool, err error)
	Run(context.Context, ChatHost) error
	Followup(context.Context, ChatHost, ChatControl, time.Time) (ChatControl, ChatControlResult, error)
	FollowupReply(context.Context, ChatHost, ChatReply) (string, error)
}

// ChatMessage carries normalized data from authenticated provider callbacks.
type ChatMessage struct {
	Provider, Tenant, App, ID, Chat, Sender, Material string
	Kind, Parent, Root, Target, Source, Conversation  string
	Direct, Threaded, ChatFallback                    bool
}

func (m message) forChat() ChatMessage {
	return ChatMessage{Provider: m.provider, Tenant: m.tenant, App: m.app, ID: m.id, Chat: m.chat, Sender: m.sender, Material: m.material,
		Kind: m.kind, Parent: m.parent, Root: m.root, Target: m.target, Source: m.source, Conversation: m.conversation,
		Direct: m.direct, Threaded: m.threaded, ChatFallback: m.chatFallback}
}

func (m ChatMessage) core() message {
	return message{provider: m.Provider, tenant: m.Tenant, app: m.App, id: m.ID, chat: m.Chat, sender: m.Sender, material: m.Material,
		kind: m.Kind, parent: m.Parent, root: m.Root, target: m.Target, source: m.Source, conversation: m.Conversation,
		direct: m.Direct, threaded: m.Threaded, chatFallback: m.ChatFallback}
}

type ChatRoutes map[string]ChatRoute

// ChatRoute is a detached view of a configured route.
type ChatRoute struct {
	Spec       map[string]json.RawMessage
	Project    ports.ProjectID
	Objective  string
	Repo, Node string
	TaskIDs    map[string]bool
}

func (r route) forChat() ChatRoute {
	spec := maps.Clone(r.spec)
	for key, raw := range spec {
		spec[key] = bytes.Clone(raw)
	}
	return ChatRoute{Spec: spec, Project: r.project, Objective: r.objective, Repo: r.repo, Node: r.node, TaskIDs: maps.Clone(r.taskIDs)}
}

func (g projectGroup) forChat() ChatRoutes {
	out := make(ChatRoutes, len(g))
	for alias, r := range g {
		out[alias] = r.forChat()
	}
	return out
}

type ChatControl struct {
	ChatMessage
	Key, State, TaskID, Association string
}

type ChatControlResult struct{ State, Code, Text string }

type ChatAssociation struct{ ID, Task, Repo string }

type ChatReply struct {
	ChatMessage
	Outcome, Association, TaskID, Text string
	InputRevision                      ports.Revision
}

// ChatInputDelivery describes the persisted input receipt selected by the host for a reply.
type ChatInputDelivery struct {
	Revision              ports.Revision
	Withdrawn, Superseded bool
	CoveredBy             ports.RunID
}

// ChatTurnAdmission carries conversation policy computed from an authenticated message.
type ChatTurnAdmission struct {
	Scope        string
	LegacyParent bool
	FollowSince  time.Time
	Summary      []ChatSummaryItem
}

type ChatTurnRecord struct {
	ChatMessage
	Key, Scope, Previous string
	AdmittedAt           time.Time
	OperationStarted     bool
	CleanupProgress      []byte
}

type ChatExchange struct{ Prompt, Answer string }

type ChatSummaryItem struct {
	Kind      string `json:"kind"`
	MessageID string `json:"message_id"`
	Label     string `json:"label,omitempty"`
	Text      string `json:"text,omitempty"`
}

type ChatSummaryRecord struct {
	Items             []ChatSummaryItem
	MessageID, TaskID string
}

type ChatSource struct{ MessageID, Text string }

type ChatCompletionWatch struct {
	ChatMessage
	Key, Scope, Repo, TaskID string
	Project                  ports.ProjectID
	Authorized               bool
	node                     string
	AdmittedAt               time.Time
}

// ChatHost serves scoped ATO operations and persists conversational work.
// Each admission, handoff, reply, or completion is an atomic host operation.
type ChatHost interface {
	AdmitTurn(context.Context, ChatTurnAdmission) (legacy bool, err error)
	NextTurn(context.Context) (ChatTurnRecord, error)
	RecentTurns(context.Context, ChatTurnRecord, time.Time, int) ([]ChatExchange, error)
	SummaryRecords(context.Context, ChatTurnRecord, time.Time, int) ([]ChatSummaryRecord, error)
	AlternativeSources(context.Context, ChatTurnRecord, string) ([]ChatSource, error)
	RecordReply(ctx context.Context, key, reply, state, code string, now time.Time) error
	HandoffTask(ctx context.Context, turnKey, repo, material, sourceMessageID, answer string, now time.Time) error
	RecordCleanupList(context.Context, string, []byte, string, time.Time) error
	CleanupList(context.Context, ChatTurnRecord) ([]byte, error)
	SaveCleanupProgress(context.Context, string, []byte) error

	DueCompletion(context.Context, time.Time) (ChatCompletionWatch, error)
	DeferCompletion(context.Context, string, time.Time) error
	RecordCompletion(ctx context.Context, watchKey, reply string, now time.Time) error

	TaskWebURL() string
	NotificationOutbox() bool
	Routes(ChatMessage) ChatRoutes
	CompletionStatus(context.Context, string) (TaskStatus, bool)
	CallOperation(context.Context, string, ports.Operation) (ATOResult, string, error)
	WorktreeFacts(context.Context, string, string) (WorktreeFacts, bool)
	CleanupWorktree(context.Context, string, string, string, string) (ATOResult, string)

	Association(context.Context) (ChatAssociation, bool, error)
	AssociatedStatus(context.Context) (TaskStatus, bool)
	AssociatedInputPreflight(context.Context) (acceptsInput, available bool)
	AssociatedInputDelivery(context.Context) (ChatInputDelivery, error)
	ReserveInput(context.Context, time.Time) error
	AppendAssociatedInput(context.Context) (revision ports.Revision, rejection ports.ErrorCode)
}

type chatHost struct {
	store   *store
	cfg     settings
	ato     submitter
	inbound *chatAdmission
	control *control
	reply   *replyIntent
}

type chatAdmission struct {
	message message
	routes  projectGroup
	now     time.Time
}

// These grants come from receiver configuration, independently of the extension.
type chatAccess struct {
	Actions    bool     `json:"allow_actions"`
	Operations bool     `json:"ato_operations"`
	Worktrees  []string `json:"worktree_repos"`
}

func (h chatHost) TaskWebURL() string              { return h.cfg.taskWebURL }
func (h chatHost) NotificationOutbox() bool        { return h.cfg.notificationOutbox }
func (h chatHost) Routes(m ChatMessage) ChatRoutes { return h.cfg.chatRoutes(m.core()).forChat() }

const (
	ChatTurn       = "chat"
	ChatCompletion = "chat_completion"
)

func NewDirectClient(timeout, headers time.Duration) *http.Client {
	return directClient(timeout, headers)
}
func InferenceOrigin(raw string) (*url.URL, error)         { return serviceBaseURL(raw, false) }
func EnvironmentSecret(name, field string) (string, error) { return secret(name, field) }

func (cfg settings) chatRoutes(m message) projectGroup {
	if cfg.chat == nil || !cfg.chat.ModelEnabled() || m.provider != "feishu" {
		return nil
	}
	if group := cfg.groupFor(m); group != nil {
		return group
	}
	if r, ok := cfg.feishuRoute(m); ok {
		return projectGroup{r.repo: r}
	}
	return nil
}

func (cfg settings) chatScope(m message) string {
	routes := cfg.chatRoutes(m)
	if len(routes) == 0 {
		return ""
	}
	scope, _ := cfg.chat.Scope(m.forChat(), routes.forChat())
	return scope
}

// chatPlacementAllowed checks frozen task handoffs and their replies.
func (cfg settings) chatPlacementAllowed(m message, scope, repo string, project ports.ProjectID, node string) bool {
	r, allowed := cfg.admissionRoute(m, repo)
	if !allowed || r.project != project || r.node != node || scope == "" {
		return false
	}
	routes := cfg.chatRoutes(m)
	if len(routes) == 0 {
		return false
	}
	grants := routes.forChat()
	if current, err := cfg.chat.Scope(m.forChat(), grants); err == nil && current == scope {
		return true
	}
	// Base-version handoffs predate node and task-ID digests. Accept that
	// scope only for a matching frozen task placement.
	legacy, ok := cfg.chat.(interface {
		LegacyPlacementScope(ChatMessage, ChatRoutes) (string, error)
	})
	if !ok {
		return false
	}
	previous, err := legacy.LegacyPlacementScope(m.forChat(), grants)
	return err == nil && previous == scope
}

func (cfg settings) freezeCommand(m message, r route, routes projectGroup) (admission, error) {
	if cfg.chat == nil || !cfg.chat.ModelEnabled() || r.project != "" || m.provider != "feishu" || m.kind != "" {
		return r.freeze(m)
	}
	a, err := r.freezeWithChatResult(m)
	if err != nil {
		return admission{}, err
	}
	a.chatScope, err = cfg.chat.Scope(m.forChat(), routes.forChat())
	return a, err
}

func (cfg settings) redactHost(s string) string {
	return RedactSecrets(s, cfg.hostSecrets)
}

func (cfg settings) redactChat(s string) string {
	s = cfg.redactHost(s)
	if cfg.chat != nil {
		s = cfg.redactHost(cfg.chat.Redact(s))
	}
	return s
}

// RedactSecrets protects the webhook and model credentials in outgoing text.
func RedactSecrets(value string, secrets []string) string {
	return string(provider.Redact([]byte(value), secrets))
}
