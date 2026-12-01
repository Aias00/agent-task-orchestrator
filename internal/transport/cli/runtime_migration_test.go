package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestRuntimeResumeTimeoutRejectsInvalidArguments(t *testing.T) {
	id := "task-" + strings.Repeat("a", 32)
	// A valid request would reach the unconfigured gateway, so USAGE
	// distinguishes rejection at the CLI from dispatch.
	for _, value := range []string{"", "9223372036854775808", "-1", "-5", "+5", "5.0", "3.6e3", " 5", "5 ", "5\n",
		"0x10", "1_000", "NaN", "５", "٣٦٠٠", strings.Repeat("9", 5000)} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), Options{Out: &out, Err: &stderr}, []string{"resume", id, "--timeout-seconds=" + value})
		var reply envelope.Result
		if err := json.Unmarshal(out.Bytes(), &reply); err != nil || code != 2 || reply.Error == nil || reply.Error.Code != ports.ErrUsage {
			t.Fatalf("timeout %.30q: exit %d envelope %.200s (%v)", value, code, &out, err)
		}
	}
	for _, flags := range [][]string{{"--timeout-seconds"}, {"--timeout-seconds", "5", "--timeout-seconds", "6"}} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), Options{Out: &out, Err: &stderr}, append([]string{"resume", id}, flags...))
		if code != 2 || !strings.Contains(out.String(), `"code":"USAGE"`) {
			t.Fatalf("flags %v: exit %d envelope %s", flags, code, &out)
		}
	}
}
