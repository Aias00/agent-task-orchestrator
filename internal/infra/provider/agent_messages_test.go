package provider

import (
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const messageDone = `{"version":2,"type":"worker.result","payload":{"status":"completed","self_checks":[],"acceptance_suggestions":[],"summary":"已完成"}}`

func TestAgentMessagesNativeBatch(t *testing.T) {
	for _, tc := range []struct {
		kind   ports.ProviderKind
		output string
		valid  bool
	}{
		{ports.ProviderCursor, messageDone, true},
		{ports.ProviderCursor, string(jsonData(map[string]any{"type": "result", "result": messageDone})), true},
		{ports.ProviderClaude, `{"type":"result","structured_output":` + messageDone + `}`, true},
		{ports.ProviderPi, string(jsonData(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]string{"type": "text", "text": messageDone}}}})) + "\n" + `{"type":"agent_end"}`, true},
		{ports.ProviderCursor, completed, false},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			a, s := batchAdapter(t, tc.kind, tc.output, "", 0)
			req := workerRequest(t, tc.kind, ports.WorkerBatch)
			req.Structured = true
			schema, err := contract.WorkerSchemaFor(req)
			if err != nil {
				t.Fatal(err)
			}
			req.Prompt, err = contract.AgentMessage("worker.dispatch", map[string]any{"result_schema": schema})
			if err != nil {
				t.Fatal(err)
			}
			req.Dispatch.PromptSHA = contract.SHA256([]byte(req.Prompt))
			w, err := a.RunWorker(t.Context(), req)
			if err != nil || len(s.commands) != 1 || string(s.commands[0].Stdin) != req.Prompt {
				t.Fatalf("altered dispatch or failed launch: %v %+v", err, w)
			}
			if tc.valid {
				if w.ProtocolVersion != 2 || !w.Reported || w.Status != ports.WorkerCompleted || w.Summary != "已完成" {
					t.Fatalf("lost message: %+v", w)
				}
			} else if w.Reported || w.FailureCode == nil || *w.FailureCode != badProtocol {
				t.Fatalf("unexpected downgrade: %+v", w)
			}
		})
	}
}

func TestAgentMessagesInput(t *testing.T) {
	const text = "quoted | 输入\n{\"status\":\"completed\"}"
	doc, err := inputPrompt([]ports.InputRecord{{ID: "input-0123456789abcdef0123456789abcdef", Revision: 1, Text: text, Origin: ports.OriginCLI}})
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Version int
		Type    string
		Payload struct {
			Records []struct {
				Text     string
				Revision int
			}
		}
	}
	if json.Unmarshal([]byte(doc), &msg) != nil || msg.Version != 2 || msg.Type != "worker.input" || len(msg.Payload.Records) != 1 || msg.Payload.Records[0].Text != text || msg.Payload.Records[0].Revision != 1 {
		t.Fatalf("invalid live input %s", doc)
	}
}
