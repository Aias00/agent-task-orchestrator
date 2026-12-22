package chatbot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestFeishuAuthorizedFollowupTopics(t *testing.T) {
	fixture := newReceiverFixture(t)
	fixture.tenant = true
	h, cfg := fixture.open(t)
	private := func(id, parent, text string) {
		t.Helper()
		raw := strings.NewReplacer("om_example", id, "oc_example", "oc_private", quotedGroup, quotedPrivate, `"message_type":`,
			fmt.Sprintf(`"parent_id":%q,"message_type":`, parent)).Replace(webhooktest.Event(t, id, text))
		if got := webhooktest.Send(h, webhooktest.Encrypt(t, raw), true); got.Code != http.StatusOK {
			t.Fatalf("private callback failed: %d", got.Code)
		}
	}
	private("om_first", "", "决定：保留旧接口")
	private("om_next", "", "继续讨论")
	private("om_reset", "", "换个话题")
	private("om_second", "", "新的讨论")
	private("om_return", "om_first", "回到旧话题")
	webhooktest.SendConversation(t, h, "om_group_a", "oc_example", "", "", "备选：FIXTURE_PRIVATE_LOG")
	webhooktest.SendConversation(t, h, "om_group_b", "oc_example", "", "", "新群话题")
	webhooktest.SendConversation(t, h, "om_group_c", "oc_example", "", "om_group_a", "接着聊")
	topics := make(map[string]string)
	var last webhook.Status
	for _, row := range statusFixture(t, fixture.dir) {
		topics[row.MessageID] = row.Conversation
		if row.MessageID == "om_group_c" {
			last = row
		}
	}
	if topics["om_first"] == "" || topics["om_first"] != topics["om_next"] || topics["om_first"] != topics["om_return"] ||
		topics["om_first"] == topics["om_reset"] || topics["om_reset"] != topics["om_second"] ||
		topics["om_group_a"] == "" || topics["om_group_a"] == topics["om_group_b"] || topics["om_group_a"] != topics["om_group_c"] {
		t.Fatalf("incorrect topic routing: %+v", topics)
	}
	host := h.ChatHost()
	m := webhook.ChatMessage{Provider: "feishu", App: "cli_example", Tenant: "tenant_example", Chat: "oc_example",
		Sender: "ou_sender", Conversation: last.Conversation}
	turn := webhook.ChatTurnRecord{ChatMessage: m, Key: last.Key, Scope: cfg.chatScope(m, host.Routes(m))}
	sources, err := host.AlternativeSources(t.Context(), turn, "备选")
	if err != nil || len(sources) != 1 || sources[0].MessageID != "om_group_a" || !strings.Contains(sources[0].Text, "FIXTURE_PRIVATE_LOG") {
		t.Fatalf("original source was not retained: %+v %v", sources, err)
	}
	records, err := host.SummaryRecords(t.Context(), turn, time.Time{}, 0)
	if err != nil || len(records) != 1 || records[0].MessageID != "om_group_a" || len(records[0].Items) != 1 {
		t.Fatalf("missing shared summary or its source: %+v %v", records, err)
	}
	item := records[0].Items[0]
	if item.MessageID != "om_group_a" || item.Label != "备选" || item.Text != "" {
		t.Fatalf("shared summary exposed raw discussion or lost its source: %+v", item)
	}
}

type interruptedFollowupHost struct {
	webhook.ChatHost
	t        *testing.T
	cancel   context.CancelFunc
	requests int
	incoming webhook.ChatControl
	last     webhook.ChatControl
}

func (h *interruptedFollowupHost) Association(context.Context) (webhook.ChatAssociation, bool, error) {
	return webhook.ChatAssociation{ID: "fixture-association", Task: webhooktest.TaskID, Repo: "demo"}, true, nil
}

func (h *interruptedFollowupHost) AssociatedInputPreflight(context.Context) (bool, bool) {
	return h.requests == 0, true
}

func (h *interruptedFollowupHost) ReserveInput(_ context.Context, _ time.Time) error {
	h.last = h.incoming
	return nil
}

func (h *interruptedFollowupHost) AppendAssociatedInput(context.Context) (ports.Revision, ports.ErrorCode) {
	if h.last.Key != "fixture-append-key" || h.last.Material != "fixture material" || h.last.Target != webhooktest.TaskID {
		h.t.Fatalf("append changed its frozen request: %+v", h.last)
	}
	h.requests++
	if h.requests == 1 {
		h.cancel()
		return 0, ""
	}
	return 1, ""
}

func TestFeishuFollowupReconcilesInterruptedAppendUsingOriginalKey(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	host := &interruptedFollowupHost{t: t, cancel: cancel}
	rt := &runtime{}
	control := webhook.ChatControl{
		ChatMessage: webhook.ChatMessage{Kind: inputCommand, Target: webhooktest.TaskID, Material: "fixture material"},
		Key:         "fixture-append-key", State: pending, Association: "fixture-association",
	}
	host.incoming = control
	saved, _, err := rt.Followup(ctx, host, control, time.Now())
	if !errors.Is(err, context.Canceled) || saved.State != inFlight || saved.TaskID != webhooktest.TaskID || host.last.State != pending {
		t.Fatalf("append was not reserved before interruption: %+v %v", saved, err)
	}
	host.incoming = saved
	saved, result, err := rt.Followup(t.Context(), host, saved, time.Now())
	if err != nil || host.requests != 2 || host.last.State != inFlight ||
		result.Code != "followup_input_stored" || !strings.Contains(result.Text, "修订 1") {
		t.Fatalf("replay did not recover the original receipt: %+v %+v %v", saved, result, err)
	}
}
