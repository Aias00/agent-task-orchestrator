package webhook

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestParseChatDecisionNoReply(t *testing.T) {
	d, err := parseChatDecision(`{"no_reply":true}`)
	if err != nil || !d.NoReply {
		t.Fatalf("expected valid no_reply decision, got %+v, %v", d, err)
	}
	if _, err := parseChatDecision(`{"no_reply":false}`); err == nil {
		t.Fatal("expected no_reply=false to be rejected")
	}
	if _, err := parseChatDecision(`{"no_reply":true,"reply":"hi"}`); err == nil {
		t.Fatal("expected combined no_reply and reply to be rejected")
	}
}

func TestChatWorkerNoReplySkipsOutboundFeishuSend(t *testing.T) {
	fixture := newReceiverFixture(t)
	h, cfg := fixture.open(t)
	webhooktest.SendConversation(t, h, "om_chatter", "oc_example", "", "", "感觉最近机器有点慢")

	model := modelFixture(t, cfg, func(_ []chatLine) string {
		return `{"no_reply":true}`
	})
	worker := chatWorker{
		host:   h.chatHost(),
		decide: model.decide,
		now:    func() time.Time { return time.Date(2026, 4, 1, 13, 0, 0, 0, time.UTC) },
	}

	if !webhooktest.Step(t, worker.step) {
		t.Fatal("expected chatWorker to handle the turn")
	}
	// Stepping the receiver should find zero queued outbound replies and zero tasks created.
	if webhooktest.Step(t, h.Step) {
		t.Fatalf("expected no outbound Feishu reply step for no_reply, got replies: %+v", fixture.replies)
	}
	if len(fixture.replies) != 0 {
		t.Fatalf("expected 0 Feishu replies, got %+v", fixture.replies)
	}
	assertNoTask(t, fixture.dir)
}
