package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type chatConfig struct {
	CodexProvider string   `json:"codex_provider,omitempty"`
	BaseURL       string   `json:"base_url"`
	TokenEnv      string   `json:"token_env,omitempty"`
	Model         string   `json:"model"`
	WorktreeRepos []string `json:"worktree_repos,omitempty"`
	ATOOperations bool     `json:"ato_operations,omitempty"`
	AllowActions  bool     `json:"allow_actions,omitempty"`
}

type chatSettings struct {
	endpoint, model, token, codexProvider string
	worktrees                             map[string]bool
	actions, operations                   bool
}

func compileChat(cfg *chatConfig, appSecret string) (*chatSettings, error) {
	if cfg == nil {
		return nil, nil
	}
	if appSecret == "" {
		return nil, errors.New("conversation requires Feishu replies")
	}
	if !visible(cfg.Model, 128) || strings.ContainsRune(cfg.Model, ' ') {
		return nil, errors.New("conversation.model must name one model")
	}
	// Apply the same fixed-origin restrictions as ATO. The inference route
	// never follows redirects, uses a proxy, or accepts a model-supplied URL.
	origin, err := atoEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, errors.New("conversation.base_url must be an HTTPS origin or a loopback HTTP origin")
	}
	u, err := url.Parse(origin)
	if err != nil {
		return nil, errors.New("invalid conversation.base_url")
	}
	u.Path = "/v1/chat/completions"
	s := &chatSettings{endpoint: u.String(), model: cfg.Model, actions: cfg.AllowActions, operations: cfg.ATOOperations, worktrees: map[string]bool{}}
	if cfg.CodexProvider != "" {
		if cfg.TokenEnv != "" || u.Scheme != "https" || !contract.ValidAlias(cfg.CodexProvider) {
			return nil, errors.New("codex_provider requires a pinned HTTPS model origin and exclusive native authentication")
		}
		u.Path = "/v1/responses"
		s.endpoint, s.codexProvider = u.String(), cfg.CodexProvider
		req, err := http.NewRequest(http.MethodPost, s.endpoint, nil)
		if err != nil || s.authorizeCodex(req) != nil {
			return nil, errors.New("configured Codex inference provider could not be matched")
		}
	} else if cfg.TokenEnv != "" {
		s.token, err = secret(cfg.TokenEnv, "conversation.token_env")
		if err != nil || strings.ContainsRune(s.token, ' ') {
			return nil, errors.New("conversation.token_env must name a bearer credential without whitespace")
		}
	} else if !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, errors.New("conversation.token_env is required outside loopback")
	}
	if len(cfg.WorktreeRepos) > 64 {
		return nil, errors.New("too many conversation worktree aliases")
	}
	for _, alias := range cfg.WorktreeRepos {
		if !contract.ValidAlias(alias) || s.worktrees[alias] {
			return nil, errors.New("invalid or duplicate conversation worktree alias")
		}
		s.worktrees[alias] = true
	}
	return s, nil
}

type chatLine struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatAction struct {
	Repo    string `json:"repo"`
	Request string `json:"request"`
}

type chatDecision struct {
	CleanupFirst int         `json:"cleanup_first"`
	CleanupList  string      `json:"cleanup_list"`
	Reply        string      `json:"reply"`
	Inspect      string      `json:"inspect"`
	Action       *chatAction `json:"action"`
}

type chatModel struct {
	cfg    *chatSettings
	client *http.Client
}

var errChatModel = errors.New("conversation inference unavailable")

func (m chatModel) decide(ctx context.Context, lines []chatLine) (chatDecision, error) {
	if m.cfg.codexProvider != "" {
		return m.decideResponses(ctx, lines)
	}
	body, err := json.Marshal(map[string]any{
		"model": m.cfg.model, "messages": lines, "stream": false,
		"max_tokens": 2000, "response_format": map[string]string{"type": "json_object"},
	})
	if err != nil || len(body) > 192<<10 {
		return chatDecision{}, errChatModel
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.endpoint, bytes.NewReader(body))
	if err != nil {
		return chatDecision{}, errChatModel
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	if m.cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+m.cfg.token)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return chatDecision{}, errChatModel
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReceiptBytes+1))
	var response struct {
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Role      string          `json:"role"`
				Content   string          `json:"content"`
				ToolCalls json.RawMessage `json:"tool_calls"`
				Function  json.RawMessage `json:"function_call"`
			} `json:"message"`
		} `json:"choices"`
	}
	if resp.StatusCode != http.StatusOK || err != nil || len(raw) > maxReceiptBytes ||
		!decodeObject(raw, &response) || len(response.Choices) != 1 {
		return chatDecision{}, errChatModel
	}
	choice := response.Choices[0]
	if choice.Finish != "stop" || choice.Message.Role != "assistant" ||
		!emptyJSON(choice.Message.ToolCalls) || !emptyJSON(choice.Message.Function) {
		return chatDecision{}, errChatModel
	}
	return parseChatDecision(choice.Message.Content)
}

func emptyJSON(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "[]":
		return true
	default:
		return false
	}
}

func parseChatDecision(content string) (chatDecision, error) {
	var d chatDecision
	raw := []byte(content)
	if len(raw) > 12<<10 || !decodeObject(raw, &d) {
		return d, errChatModel
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&d) != nil {
		return d, errChatModel
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if len(fields) != 1 {
		return d, errChatModel
	}
	d.Reply = strings.TrimSpace(d.Reply)
	switch {
	case validMaterial(d.Reply, maxChatReplyBytes):
		return d, nil
	case contract.ValidAlias(d.Inspect), contract.ValidAlias(d.CleanupList), d.CleanupFirst > 0:
		return d, nil
	case d.Action != nil &&
		contract.ValidAlias(d.Action.Repo) && validMaterial(strings.TrimSpace(d.Action.Request), maxTaskBytes):
		return d, nil
	default:
		return chatDecision{}, errChatModel
	}
}

func (s submitter) worktreeFacts(ctx context.Context, alias string) (gitops.WorktreeFacts, bool) {
	var facts gitops.WorktreeFacts
	if !contract.ValidAlias(alias) {
		return facts, false
	}
	endpoint := strings.TrimSuffix(s.endpoint, submitPath) + "/api/v1/repositories/" + alias + "/worktrees"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return facts, false
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	resp, err := s.client.Do(req)
	if err != nil {
		return facts, false
	}
	defer resp.Body.Close()
	var result envelope.Result
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReceiptBytes+1))
	ok := err == nil && len(raw) <= maxReceiptBytes && resp.StatusCode == http.StatusOK &&
		decodeObject(raw, &result) && result.OK && result.Error == nil && result.SchemaVersion == ports.EnvelopeVersion &&
		decodeObject(result.Data, &facts) && string(facts.Repo) == alias && len(facts.Worktrees) <= 32
	return facts, ok
}

func newChatModel(cfg *chatSettings) chatModel {
	return chatModel{cfg: cfg, client: directClient(90*time.Second, 60*time.Second)}
}
