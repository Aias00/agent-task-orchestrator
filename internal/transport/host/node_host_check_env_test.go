package host

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

type nodeCheckProducts struct {
	ports.Products
	id ports.ProductID
}

func (p nodeCheckProducts) Snapshot(_ context.Context, wt ports.Worktree) (ports.Product, error) {
	return ports.Product{ID: p.id, Base: wt.Base}, nil
}

type nodeCheckExec struct {
	ports.Exec
	t       *testing.T
	secrets []string
}

func (e nodeCheckExec) Run(_ context.Context, q ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
	e.t.Helper()
	if !slices.Contains(q.Env, "ORDINARY=provided") {
		e.t.Fatal("the configured launcher environment did not reach the host check")
	}
	for _, entry := range q.Env {
		for _, secret := range e.secrets {
			if strings.Contains(entry, secret) {
				e.t.Fatal("host check environment retained a protected value")
			}
		}
	}
	return ports.ProcessResult{ExitCode: new(0), Code: "OK", Cleanup: ports.ProcessExited,
		Stdout: []byte("before " + strings.Join(e.secrets, " ") + " after")}, nil
}

func TestNodeHostCheckEnvironmentScrubsAndRedactsProtectedValues(t *testing.T) {
	secrets := []string{"fixture-node-token", "fixture-controller-token", "fixture-configured-credential"}
	t.Setenv("FIXTURE_RPC_CREDENTIAL", secrets[2])
	s := Services{App: &application.Local{Launcher: &runtime.Launcher{Environment: []string{
		"ORDINARY=provided", "NODE=prefix-" + secrets[0], "COPY=" + secrets[1], "FIXTURE_RPC_CREDENTIAL=" + secrets[2],
		"OTHER=https://fixture/" + secrets[2],
	}}}}
	sum := contract.SHA256([]byte("candidate"))
	wt := ports.Worktree{Path: t.TempDir(), Base: ports.GitOID(strings.Repeat("a", 40))}
	checks := verification.Checks{TransportCredentialNames: []string{"FIXTURE_RPC_CREDENTIAL"},
		Exec: nodeCheckExec{t: t, secrets: secrets}, Products: nodeCheckProducts{id: ports.ProductID("product-" + string(sum))}}
	checks.TransportCredentialValues = hostCheckCredentialValues(checks, secrets[:2])
	s.stripLauncherCredentials(checks.TransportCredentialNames, secrets[:2]...)
	checks.Env = s.LauncherEnvironment()

	h := ports.HostCheckHandoff{Open: &ports.EventRef{}, Plan: &ports.HostCheckPlan{
		Candidate: ports.HostCheckCandidate{Base: wt.Base, SourceSHA: sum},
		Commands:  []ports.HostCheckCommand{{Criterion: "fixture", Argv: []string{"fixture-check"}}},
	}}
	report, err := checks.ExecuteFrozenHostCheck(t.Context(), h, ports.HostCheckLease{ExpiresAt: time.Now().Add(time.Minute)}, wt, ports.ExecHooks{})
	if err != nil || len(report.Commands) != 1 {
		t.Fatalf("executing host check: %v", err)
	}
	excerpt := report.Commands[0].Excerpt
	if !strings.HasPrefix(excerpt, "before ") || !strings.HasSuffix(excerpt, " after") {
		t.Fatalf("redaction discarded ordinary output: %q", excerpt)
	}
	for _, secret := range secrets {
		if strings.Contains(excerpt, secret) {
			t.Fatal("host check excerpt retained a protected value")
		}
	}
}
