package host

import (
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func TestServiceNetworkLaunchEnvironment(t *testing.T) {
	const key, secret = "ATO_SERVER_TOKEN_FIXTURE", "synthetic-service-bearer-01234567"
	t.Setenv(key, secret)
	t.Setenv("ATO_SERVER_MISC", "private")
	t.Setenv("ATO_SUBMISSION_KIND", "codex")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "synthetic-ambient-conversation")
	t.Setenv("ATO_ACTOR_FILE", "/synthetic/actor")
	t.Setenv("CODEX_THREAD_ID", "synthetic-thread")
	launcher := &runtime.Launcher{Environment: []string{
		key + "=" + secret, "COPIED_SECRET=Bearer " + secret, "RENAMED=" + secret,
		"ATO_SERVER_MISC=private", "ATO_CLUSTER_MISC=private", "ATO_SUBMISSION_KIND=codex",
		"ANTIGRAVITY_CONVERSATION_ID=synthetic-ambient-conversation", "ATO_ACTOR_FILE=/synthetic/actor",
		"CODEX_THREAD_ID=synthetic-thread", "CLAUDE_CODE_SESSION_ID=synthetic-claude", "KEEP=fixture",
	}}
	services := &Services{Local: &sqlite.Local{}, App: &application.Local{Launcher: launcher}, Queries: &LocalQueries{}, Gateway: &gateway.Gateway{}}
	if err := services.ConfigureLocal(auth.Config{CredentialNames: []string{key}}); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(launcher.Environment, []string{"KEEP=fixture"}) {
		var keys []string
		for _, v := range launcher.Environment {
			name, _, _ := strings.Cut(v, "=")
			keys = append(keys, name)
		}
		t.Fatalf("network launcher left unexpected environment keys: %v", keys)
	}

	for _, origin := range []ports.Origin{ports.OriginREST, ports.OriginMCP} {
		got, err := SubmissionOrigin(t.Context(), ports.Caller{Origin: origin})
		if err != nil || got.Kind != string(origin) || got.SessionID != nil {
			t.Fatalf("network origin became bound: %+v %v", got, err)
		}
	}
	got, err := SubmissionOrigin(t.Context(), ports.Caller{Origin: ports.OriginCLI})
	if err != nil || got.Kind != "codex" {
		t.Fatalf("CLI origin changed: %+v %v", got, err)
	}
}
