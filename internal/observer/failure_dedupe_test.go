package observer

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestFailureNoticeCoverage(t *testing.T) {
	target := "00000000-0000-0000-0000-000000000001"
	for _, state := range []ports.NoticeState{
		ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown, ports.NoticeMuted,
	} {
		if !coversFailure(ports.Notification{State: state, Target: &target}) {
			t.Errorf("routed %s must suppress duplicate delivery", state)
		}
	}
	for _, state := range []ports.NoticeState{ports.NoticeUnsupported, ports.NoticeCancelled, "unavailable"} {
		if coversFailure(ports.Notification{State: state, Target: &target}) {
			t.Errorf("%s must leave the fallback available", state)
		}
	}
	if coversFailure(ports.Notification{State: ports.NoticePending}) {
		t.Error("an unrouted notice must leave the fallback available")
	}
}
