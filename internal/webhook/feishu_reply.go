package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const feishuAPI = "https://open.feishu.cn/open-apis"

type feishuReplies struct {
	app, secret string
	client      *http.Client
	mu          sync.Mutex
	token       string
	refreshAt   time.Time
}

func (f *feishuReplies) tenantToken(ctx context.Context) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	if now.Before(f.refreshAt) {
		return f.token
	}
	var result struct {
		Code   *int   `json:"code"`
		Token  string `json:"tenant_access_token"`
		Expire int64  `json:"expire"`
	}
	credentials := map[string]string{"app_id": f.app, "app_secret": f.secret}
	if !f.post(ctx, "/auth/v3/tenant_access_token/internal", "", credentials, &result) ||
		result.Code == nil || *result.Code != 0 || result.Expire <= 0 ||
		!Visible(result.Token, 4096) || strings.ContainsRune(result.Token, ' ') {
		return ""
	}
	f.token = result.Token
	f.refreshAt = now.Add(time.Duration(min(result.Expire, 7200)-60) * time.Second)
	return f.token
}

// The caller durably reserves r before this method can send a reply.
func (f *feishuReplies) send(ctx context.Context, r replyIntent) (id, state string) {
	digest, _ := strings.CutPrefix(r.key, webhookKeyPrefix)
	if r.app != f.app || !feishuID(r.id, "om_") || !contract.ValidSHA(ports.SHA256(digest)) {
		return "", "unavailable"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	token := f.tenantToken(ctx)
	if token == "" {
		return "", "unavailable"
	}
	content, _ := json.Marshal(map[string]string{"text": r.text})
	body := map[string]string{"msg_type": "text", "content": string(content), "uuid": digest[:32]}
	var result struct {
		Code *int `json:"code"`
		Data struct {
			ID     string `json:"message_id"`
			Chat   string `json:"chat_id"`
			Parent string `json:"parent_id"`
		} `json:"data"`
	}
	if !f.post(ctx, "/im/v1/messages/"+r.id+"/reply", token, body, &result) ||
		result.Code == nil || *result.Code != 0 || !feishuID(result.Data.ID, "om_") || result.Data.ID == r.id ||
		(result.Data.Chat != "" && result.Data.Chat != r.chat) ||
		(result.Data.Parent != "" && result.Data.Parent != r.id) {
		// The reply request may already have created a message.
		return "", uncertain
	}
	return result.Data.ID, "sent"
}

func (f *feishuReplies) post(ctx context.Context, path, token string, body map[string]string, dst any) bool {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, feishuAPI+path, bytes.NewReader(raw))
	if err != nil {
		return false
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	raw, err = io.ReadAll(io.LimitReader(resp.Body, maxReceiptBytes+1))
	return err == nil && len(raw) <= maxReceiptBytes && DecodeObject(raw, dst)
}

func (f *feishuReplies) sendNotice(ctx context.Context, token, kind, id, delivery, text string) string {
	content, _ := json.Marshal(map[string]string{"text": text})
	body := map[string]string{"receive_id": id, "msg_type": "text", "content": string(content), "uuid": delivery[:32]}
	var result struct {
		Code *int `json:"code"`
		Data struct {
			ID   string `json:"message_id"`
			Chat string `json:"chat_id"`
		} `json:"data"`
	}
	if !f.post(ctx, "/im/v1/messages?receive_id_type="+kind, token, body, &result) ||
		result.Code == nil || *result.Code != 0 || !feishuID(result.Data.ID, "om_") ||
		kind == "chat_id" && result.Data.Chat != id {
		return ""
	}
	return result.Data.ID
}
