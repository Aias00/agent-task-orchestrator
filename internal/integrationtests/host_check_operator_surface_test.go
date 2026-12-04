package integrationtests

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestHostCheckOperatorSurface(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires a temporary Git worktree")
	}
	t.Run("failed assertion returns to the same task", func(t *testing.T) {
		testHostCheckReceiptAndResume(t, "failed", true)
	})
	t.Run("user decision retains its own authority", func(t *testing.T) {
		f := newLocal(t)
		f.seed(t, taskOne, runOne, f.repo)
		f.claim(t, taskOne, runOne)
		_, err := f.store.OpenQuestion(f.ctx, ports.Question{
			TaskID: taskOne, ID: "request-00000000000000000000000000000001", Kind: "question", Text: "Choose the fixture option.",
		}, nil)
		must(t, err)
		card := hostOperatorCard(t, f)
		if card.DisplayPhase != ports.PhaseNeedsInput || card.Responsible != ports.ResponsibleHuman || card.HostCheck != nil || !slices.Contains(card.AllowedActions, "answer") {
			t.Fatalf("question lost its bound decision: %+v", card)
		}
	})
}

func hostOperatorCard(t *testing.T, f *localFixture) ports.ExecutionCard {
	t.Helper()
	f.gw.Backend.ExecutionBoard = application.ExecutionBoard{Reader: sqlite.ExecutionBoard{Tasks: f.queries.Store, Auth: f.gw.Backend.Authorizer}}
	reply := f.gw.CallBoard(f.ctx, auth.LocalCaller(), ports.OpExecutionBoard, map[string]any{})
	requireReply(t, reply, "")
	raw, err := json.Marshal(reply.Data)
	must(t, err)
	page := decode[ports.ExecutionBoardPage](t, raw)
	if len(page.Groups) != 1 {
		t.Fatalf("unexpected board groups: %s", raw)
	}
	return page.Groups[0].Root
}

func assertHostOperatorSurface(t *testing.T, r *reviewRegression, run ports.RunID, phase string,
	responsible ports.ExecutionResponsible, assigned ports.NodeID, result string,
) {
	t.Helper()
	var out, stderr bytes.Buffer
	if code := cli.Run(r.ctx, cli.Options{Gateway: r.gw, Out: &out, Err: &stderr}, []string{"status", string(taskOne)}); code != 0 {
		t.Fatalf("status failed: %s %s", out.String(), stderr.String())
	}
	reply := decode[envelope.Result](t, out.Bytes())
	requireReply(t, reply, "")
	raw, err := json.Marshal(reply.Data)
	must(t, err)
	status := decode[struct {
		Next string                  `json:"next_step"`
		Host ports.HostCheckGuidance `json:"host_check_handoff"`
	}](t, raw)
	g := status.Host
	if !g.BindsRun(&run) || g.Phase != phase || g.ProgressAt == nil || g.Progress == "" || status.Next != g.Next ||
		g.Next == "" || g.HostResult != result || (assigned == "") != (g.Assignee == nil) ||
		g.Assignee != nil && g.Assignee.Node != assigned || g.WorkerProbe == nil || g.WorkerProbe.State != ports.ObservationUnavailable {
		t.Fatalf("wrong CLI guidance: %+v", g)
	}
	if result == "failed" && (g.Receipt == 0 || !slices.Equal(g.Failed, []string{"behavior"})) {
		t.Fatalf("missing host failure evidence: %+v", g)
	}
	card := hostOperatorCard(t, r.localFixture)
	if card.HostCheck == nil || card.HostCheck.Phase != phase || card.Responsible != responsible ||
		card.NextStep != g.Next || card.HostCheck.ProgressAt == nil || !card.HostCheck.ProgressAt.Equal(*g.ProgressAt) ||
		(card.HostCheck.Assignee == nil) != (assigned == "") || card.HostCheck.HostResult != result {
		t.Fatalf("board diverges from CLI: %+v", card)
	}
	if phase == "waiting_host" {
		out.Reset()
		if code := cli.Run(r.ctx, cli.Options{Gateway: r.gw, Out: &out, Err: &stderr}, []string{"resume", string(taskOne)}); code == 0 {
			t.Fatal("ordinary resume advanced without host evidence")
		}
		reply := decode[envelope.Result](t, out.Bytes())
		requireReply(t, reply, ports.ErrHostCheckHandoffPending)
		if !strings.Contains(reply.Error.Message, g.Next) || strings.Contains(reply.Error.Message, "Assigned node:") ||
			slices.Contains(card.AllowedActions, "resume") {
			t.Fatalf("wrong resume diagnosis: %+v", reply.Error)
		}
	}
}
