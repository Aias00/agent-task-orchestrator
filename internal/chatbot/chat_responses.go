package chatbot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

// The Responses adapter sends conversation text only. No native shell, MCP,
// previous_response_id, or model-selected tool is part of this protocol.
func (m chatModel) decideResponses(ctx context.Context, lines []chatLine) (chatDecision, error) {
	if len(lines) < 2 || lines[0].Role != "system" {
		return chatDecision{}, errChatModel
	}
	payload, err := json.Marshal(map[string]any{
		"model": m.cfg.model, "instructions": lines[0].Content, "input": lines[1:],
		"stream": true, "store": false, "tools": []any{},
	})
	if err != nil || len(payload) > 192<<10 {
		return chatDecision{}, errChatModel
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.endpoint, bytes.NewReader(payload))
	if err != nil {
		return chatDecision{}, errChatModel
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if m.cfg.codexProvider != "" {
		if err := m.cfg.authorizeCodex(req); err != nil {
			return chatDecision{}, errChatModel
		}
	} else if m.cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+m.cfg.token)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return chatDecision{}, errChatModel
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return chatDecision{}, errChatModel
	}
	const maxResponse = 1 << 20
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	r := &io.LimitedReader{R: resp.Body, N: maxResponse + 1}
	switch media {
	case "application/json":
		raw, err := io.ReadAll(r)
		if err == nil && r.N > 0 {
			return responseDecision(raw)
		}
	case "text/event-stream":
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 4096), maxResponse)
		var data []string
		var finished []json.RawMessage
		for sc.Scan() && r.N > 0 {
			line := sc.Text()
			if value, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(value, " "))
			}
			if line != "" || len(data) == 0 {
				continue
			}
			var event struct {
				Type     string          `json:"type"`
				Item     json.RawMessage `json:"item"`
				Response json.RawMessage `json:"response"`
			}
			if err := json.Unmarshal([]byte(strings.Join(data, "\n")), &event); err != nil {
				break
			}
			data = nil
			switch event.Type {
			case "response.output_item.done":
				if len(finished) >= 64 {
					return chatDecision{}, errChatModel
				}
				finished = append(finished, event.Item)
			case "response.completed":
				var terminal struct {
					Status string
					Output []json.RawMessage
				}
				if json.Unmarshal(event.Response, &terminal) != nil || terminal.Status != "completed" {
					return chatDecision{}, errChatModel
				}
				if len(terminal.Output) == 0 {
					terminal.Output = finished
				}
				complete, err := json.Marshal(terminal)
				if err != nil {
					return chatDecision{}, errChatModel
				}
				return responseDecision(complete)
			case "error", "response.incomplete", "response.failed":
				return chatDecision{}, errChatModel
			}
		}
	}
	return chatDecision{}, errChatModel
}

func responseDecision(raw []byte) (chatDecision, error) {
	var result struct {
		Status string `json:"status"`
		Output []struct {
			Type, Role string
			Content    []struct{ Type, Text string }
		} `json:"output"`
	}
	if !webhook.DecodeObject(raw, &result) || result.Status != "completed" {
		return chatDecision{}, errChatModel
	}
	var answer string
	for _, item := range result.Output {
		if item.Type == "reasoning" {
			continue
		}
		if item.Type != "message" || item.Role != "assistant" || len(item.Content) != 1 ||
			item.Content[0].Type != "output_text" || answer != "" {
			return chatDecision{}, errChatModel
		}
		answer = item.Content[0].Text
	}
	return parseChatDecision(answer)
}
