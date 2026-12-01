package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type captureTriggerReceiver struct {
	gotDeadline bool
	called      int
}

func (c *captureTriggerReceiver) ReceiveTrigger(ctx context.Context, _ ports.ProjectID, _ string, _ ports.TriggerDelivery) (ports.TriggerReceipt, error) {
	c.called++
	_, c.gotDeadline = ctx.Deadline()
	return ports.TriggerReceipt{ID: "req-1", State: "pending"}, nil
}

func TestAutomationIngressBoundsSlotsHostAndDeadline(t *testing.T) {
	const secret = "webhook-ingress-fixture-secret"
	t.Setenv("ATO_TEST_AUTOMATION_SECRET", secret)
	src, err := LoadAutomationSource("synth", AutomationSource{
		Project:    "project-11111111111111111111111111111111",
		Rule:       "wake",
		Provider:   "synthetic",
		Repository: "org/demo",
		SecretEnv:  "ATO_TEST_AUTOMATION_SECRET",
	})
	if err != nil {
		t.Fatalf("load source: %v", err)
	}
	body := `{"delivery_id":"del-1","event":"pipeline.ready","repository_name":"org/demo","actor":"alice"}`
	sign := func(raw string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(raw))
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	recv := &captureTriggerReceiver{}
	slots := make(chan struct{}, 1)
	ingress := AutomationIngress{
		Sources:      map[string]AutomationSource{"synth": src},
		Receiver:     recv,
		Slots:        slots,
		AllowedHosts: map[string]bool{"127.0.0.1:8789": true},
	}

	// Disallowed Host is rejected with 403.
	reqBadHost := httptest.NewRequest(http.MethodPost, AutomationPath+"synth", strings.NewReader(body))
	reqBadHost.Host = "evil.example.invalid"
	reqBadHost.Header.Set("X-ATO-Signature-256", sign(body))
	wBadHost := httptest.NewRecorder()
	ingress.ServeHTTP(wBadHost, reqBadHost)
	if wBadHost.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed Host, got %d", wBadHost.Code)
	}

	// Saturated Slots returns 503 immediately.
	slots <- struct{}{}
	reqBusy := httptest.NewRequest(http.MethodPost, AutomationPath+"synth", strings.NewReader(body))
	reqBusy.Host = "127.0.0.1:8789"
	reqBusy.Header.Set("X-ATO-Signature-256", sign(body))
	wBusy := httptest.NewRecorder()
	ingress.ServeHTTP(wBusy, reqBusy)
	<-slots
	if wBusy.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when Slots full, got %d", wBusy.Code)
	}

	// Valid request succeeds with deadline and nosniff header.
	reqOK := httptest.NewRequest(http.MethodPost, AutomationPath+"synth", strings.NewReader(body))
	reqOK.Host = "127.0.0.1:8789"
	reqOK.Header.Set("X-ATO-Signature-256", sign(body))
	wOK := httptest.NewRecorder()
	ingress.ServeHTTP(wOK, reqOK)
	if wOK.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for valid webhook, got %d body=%s", wOK.Code, wOK.Body.String())
	}
	if wOK.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected X-Content-Type-Options: nosniff")
	}
	if recv.called != 1 || !recv.gotDeadline {
		t.Fatalf("expected receiver called once with context deadline, called=%d deadline=%v", recv.called, recv.gotDeadline)
	}
}
