package nativeevidence

import (
	"path/filepath"
	"strings"
	"testing"
)

const completeTurn = `{"type":"turn.completed"}`

func tape(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.jsonl")
	writeFixture(t, path, strings.Join(lines, "\n")+"\n")
	return path
}

func TestNativeEvidenceApprovalFailure(t *testing.T) {
	path := tape(t, `{"type":"item.completed","item":{"type":"mcp_tool_call","status":"failed","error":{"message":"approval required"}}}`, completeTurn)
	calls, err := nativeCalls(path)
	requireError(t, err, "MCP call failed")
	if len(calls) != 0 {
		t.Fatalf("approval failure yielded calls: %+v", calls)
	}
}

func TestNativeEvidenceBusinessDenial(t *testing.T) {
	for _, result := range []string{
		`{"structured_content":{"ok":false}}`,
		`{"structuredContent":{"ok":false},"content":[{"type":"text","text":"{\"ok\":true}"}]}`,
		`{"content":[{"type":"text","text":"{\"ok\":false}"}]}`,
		`{"structured_content":{"ok":true},"isError":true}`,
		`{"structured_content":{"ok":1}}`,
		`{"structured_content":{"OK":true}}`,
	} {
		path := tape(t, `{"type":"item.completed","item":{"type":"mcp_tool_call","status":"completed","result":`+result+`}}`, completeTurn)
		calls, err := nativeCalls(path)
		requireError(t, err, "business call failed")
		if len(calls) != 0 {
			t.Fatalf("business denial yielded calls: %+v", calls)
		}
	}
}

func TestNativeEvidenceIncompleteTurn(t *testing.T) {
	for _, events := range [][]string{
		{`{"type":"turn.started"}`},
		{`{"type":"turn.started"}`, completeTurn, `{"type":"turn.started"}`},
		{`{"type":"turn.started"}`, `{"type":"turn.failed"}`, completeTurn},
	} {
		calls, err := nativeCalls(tape(t, events...))
		requireError(t, err, "did not complete")
		if len(calls) != 0 {
			t.Fatalf("incomplete turn yielded calls: %+v", calls)
		}
	}
	_, err := nativeCalls(tape(t, `{"type":"turn.started"`, completeTurn))
	requireError(t, err, "invalid JSONL event")
}

func TestNativeEvidenceProseIsNotToolEvidence(t *testing.T) {
	path := tape(t, `{"type":"item.completed","item":{"type":"agent_message","text":"All MCP calls succeeded"}}`, completeTurn)
	calls, err := nativeCalls(path)
	if err != nil || len(calls) != 0 {
		t.Fatalf("nativeCalls() = %+v, %v, want no native calls", calls, err)
	}

	path = tape(t, `{"type":"item.completed","item":{"type":"mcp_tool_call","status":"completed","server":"other","tool":"ato_status","result":{"structured_content":{"ok":true}}}}`, completeTurn)
	_, err = nativeCalls(path)
	requireError(t, err, "Unexpected native MCP tool identity")
}
