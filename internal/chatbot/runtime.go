// Package chatbot implements the optional Feishu conversation extension.
package chatbot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

// New configures the extension. Followup controls can run without a model.
func New(config webhook.ChatConfig) (webhook.ChatRuntime, error) {
	var raw *chatConfig
	if len(config.Conversation) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(config.Conversation))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&raw); err != nil {
			return nil, errors.New("invalid webhook config fields")
		}
	}
	chat, err := compileChat(raw, config.FeishuReplies)
	if err != nil {
		return nil, err
	}
	return &runtime{chat: chat, redactHost: config.Redact}, nil
}

type runtime struct {
	chat       *chatSettings
	redactHost func(string) string
}

func (r *runtime) ModelEnabled() bool { return r.chat != nil }

func (r *runtime) IsOperation(text string) bool {
	return r.chat != nil && r.chat.operations && isOperationCommand(text)
}

func (r *runtime) Scope(m webhook.ChatMessage, routes webhook.ChatRoutes) (string, error) {
	return r.chat.scope(m, routes, false)
}

func (r *runtime) LegacyPlacementScope(m webhook.ChatMessage, routes webhook.ChatRoutes) (string, error) {
	return r.chat.scope(m, routes, true)
}

func (r *runtime) Run(ctx context.Context, host webhook.ChatHost) error {
	model := newChatModel(r.chat)
	defer model.client.CloseIdleConnections()
	chat := chatWorker{runtime: r, host: host,
		decide: model.decide, inspect: host.WorktreeFacts, now: time.Now}
	return chat.run(ctx)
}

func (r *runtime) chatScope(m webhook.ChatMessage, routes webhook.ChatRoutes) string {
	if len(routes) == 0 {
		return ""
	}
	scope, _ := r.Scope(m, routes)
	return scope
}

func (r *runtime) Redact(s string) string {
	if r.redactHost != nil {
		s = r.redactHost(s)
	}
	if r.chat != nil {
		s = webhook.RedactSecrets(s, []string{r.chat.token})
	}
	return s
}

const (
	taskUnavailable = "当前无法查询此任务。"
	maxReceiptBytes = 64 << 10
	maxTaskBytes    = 2048
	pending         = "pending"
	rejected        = "rejected"
	inFlight        = "in_flight"
	uncertain       = "uncertain"
	inputCommand    = "input"
	followupDenied  = "当前会话无法操作该任务。"
	inputUncertain  = "无法确认补充材料是否已保存。请在 ATO 核对补充记录。"
)

func validMaterial(text string, limit int) bool {
	return text != "" && len(text) <= limit &&
		strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) == -1
}

func visible(s string, max int) bool {
	return s != "" && len(s) <= max && strings.IndexFunc(s, func(r rune) bool { return r < 32 || r > 126 }) == -1
}

func decodeObject(raw []byte, dst any) bool {
	_, err := (contract.Codec{}).StrictObject(raw, ports.ErrInvalidJSON)
	return err == nil && json.Unmarshal(raw, dst) == nil
}
