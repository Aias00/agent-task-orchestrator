package webhook

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestFeishuAuthorizedFollowupTopics(t *testing.T) {
	fixture := newReceiverFixture(t)
	fixture.tenant = true
	h, _ := fixture.open(t)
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
	var last Status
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
	host := h.chatHost()
	m := message{provider: "feishu", app: "cli_example", tenant: "tenant_example", chat: "oc_example",
		sender: "ou_sender", conversation: last.Conversation}
	turn := chatTurnRecord{message: m, Key: last.Key, Scope: host.cfg.chatScope(m)}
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
