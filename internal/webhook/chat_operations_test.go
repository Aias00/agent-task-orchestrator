package webhook

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestOperationReplyTruncatesLongLineAtRuneBoundary(t *testing.T) {
	prefix := strings.Repeat("a", maxChatReplyBytes-2)
	op := ports.Operation(prefix + "汉字")
	reply := operationReply(op, envelope.OK(map[string]any{}))
	if !utf8.ValidString(reply) || reply != prefix+"\n…" {
		t.Fatalf("expected truncation before the split rune, got %d bytes (valid UTF-8: %t)", len(reply), utf8.ValidString(reply))
	}
}
