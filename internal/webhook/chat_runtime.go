package webhook

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
)

type chatAdmissionPolicy struct {
	Scope        string
	LegacyParent bool
	FollowSince  time.Time
	Summary      []chatSummaryItem
}

type chatTurnRecord struct {
	message
	Key, Scope, Previous string
	AdmittedAt           time.Time
	OperationStarted     bool
	CleanupProgress      []byte
}

type chatExchange struct{ Prompt, Answer string }

type chatSummaryItem struct {
	Kind      string `json:"kind"`
	MessageID string `json:"message_id"`
	Label     string `json:"label,omitempty"`
	Text      string `json:"text,omitempty"`
}

type chatSummaryRecord struct {
	Items             []chatSummaryItem
	MessageID, TaskID string
}

type chatSource struct{ MessageID, Text string }

type chatCompletionWatch struct {
	message
	Key, Scope, Repo, TaskID string
	Project                  ports.ProjectID
	Authorized               bool
	node                     string
	AdmittedAt               time.Time
}

type chatHost struct {
	store *store
	cfg   settings
	ato   submitter
}

const (
	chatTurnKind       = "chat"
	chatCompletionKind = "chat_completion"
)

func (cfg settings) chatRoutes(m message) projectGroup {
	if cfg.chat == nil || m.provider != "feishu" {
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
	scope, _ := cfg.chat.scope(m, routes)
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
	current, err := cfg.chat.scope(m, routes)
	return err == nil && current == scope
}

func (cfg settings) freezeCommand(m message, r route, routes projectGroup) (admission, error) {
	if cfg.chat == nil || r.project != "" || m.provider != "feishu" || m.kind != "" {
		return r.freeze(m)
	}
	a, err := r.freezeWithChatResult(m)
	if err != nil {
		return admission{}, err
	}
	a.chatScope, err = cfg.chat.scope(m, routes)
	return a, err
}

func (cfg settings) redactHost(s string) string {
	return redactSecrets(s, cfg.hostSecrets)
}

func (cfg settings) redactChat(s string) string {
	s = cfg.redactHost(s)
	if cfg.chat != nil {
		s = redactSecrets(s, []string{cfg.chat.token})
	}
	return s
}

// redactSecrets protects the webhook and model credentials in outgoing text.
func redactSecrets(value string, secrets []string) string {
	return string(provider.Redact([]byte(value), secrets))
}
