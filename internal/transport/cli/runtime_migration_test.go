package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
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

type resumeMetadataRecorder struct {
	ports.TaskCommands
	requests []ports.ResumeRequest
}

func (c *resumeMetadataRecorder) Resume(_ context.Context, _ ports.Caller, req ports.ResumeRequest) (ports.ControlReceipt, error) {
	c.requests = append(c.requests, req)
	return ports.ControlReceipt{}, nil
}

func TestResumePreservesOptionalDecimalMetadata(t *testing.T) {
	id := "task-" + strings.Repeat("a", 32)
	zero, eight, max := int64(0), int64(8), int64(math.MaxInt64)
	for _, tc := range []struct {
		name  string
		flags []string
		want  *int64
	}{
		{"omitted", nil, nil},
		{"zero", []string{"--timeout-seconds=0"}, &zero},
		{"leading zero", []string{"--timeout-seconds", "0008"}, &eight},
		{"largest value", []string{"--timeout-seconds=9223372036854775807"}, &max},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commands := &resumeMetadataRecorder{}
			var out bytes.Buffer
			opts := Options{Out: &out, Gateway: &gateway.Gateway{Backend: gateway.Backend{Commands: commands}}}
			code := Run(t.Context(), opts, append([]string{"resume", id}, tc.flags...))
			if code != 0 || len(commands.requests) != 1 || !reflect.DeepEqual(commands.requests[0].LegacyTimeoutSeconds, tc.want) {
				t.Fatalf("exit %d, response %s, dispatched %+v", code, &out, commands.requests)
			}
		})
	}
	var out, stderr bytes.Buffer
	code := Run(t.Context(), Options{Out: &out, Err: &stderr}, []string{"status", id, "--timeout-seconds=0"})
	var reply envelope.Result
	if err := json.Unmarshal(out.Bytes(), &reply); err != nil || code != 2 || reply.Error == nil || reply.Error.Code != ports.ErrUsage {
		t.Fatalf("status accepted resume metadata or returned the wrong error: exit %d, %s", code, &out)
	}
}
