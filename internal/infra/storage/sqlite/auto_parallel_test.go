package sqlite

import (
	"bytes"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
)

func TestAutoParallelClusterMirror(t *testing.T) {
	local, ctx, _ := fixtureLocal(t)
	must(t, InitializeParents(ctx, local.path))
	codec := contract.Codec{}
	mirrors, err := OpenParents(ctx, local.path, codec, false)
	must(t, err)
	defer mirrors.Close()
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "fixture-node"}
	admission := parentfixture.PathAdmission(t, true)
	variant := func(mode string) ports.ParentAdmission {
		t.Helper()
		a := admission
		a.Definition.Document = bytes.Replace(a.Definition.Document, []byte(`"max_parallel":1`), []byte(`"max_parallel":`+mode), 1)
		return a
	}
	auto, _, err := record.NewParentForStore(codec, variant(`"auto"`), "cluster", node.Cluster)
	must(t, err)
	fixed, err := record.ParentForCreate(codec, variant("16"), auto.Task.ID, "cluster", node.Cluster)
	must(t, err)
	repo := auto.Definition.NodeRepositories[node.Node]
	save := func(p ports.ParentSnapshot) error {
		return mirrors.SaveClusterMirror(ctx, p, node, repo, p.Definition.Digest)
	}
	initial := auto.ParentSnapshot
	initial.Definition.Digest = fixed.SpecDigest
	if err := save(initial); !ports.Is(err, ports.ErrStateCorrupt) {
		t.Errorf("accepted auto with the fixed digest on insert: %v", err)
	}
	if _, err := mirrors.Parent(ctx, auto.Task.ID); !ports.Is(err, ports.ErrNotFound) {
		t.Errorf("failed insert left a mirror: %v", err)
	}

	must(t, save(auto.ParentSnapshot))
	prior, err := mirrors.Parent(ctx, auto.Task.ID)
	must(t, err)
	if !prior.Mirror || !prior.Definition.AutoParallel || prior.Definition.MaxParallel != 16 {
		t.Fatal("auto mirror did not survive SQLite reload")
	}
	update := auto.ParentSnapshot
	update.Epoch++
	update.Definition = fixed.Definition
	update.Definition.Digest = auto.SpecDigest
	if err := save(update); !ports.Is(err, ports.ErrStateCorrupt) {
		t.Errorf("accepted fixed 16 with the auto digest on update: %v", err)
	}
	saved, err := mirrors.Parent(ctx, auto.Task.ID)
	must(t, err)
	if !saved.Definition.AutoParallel || saved.Definition.Digest != prior.Definition.Digest || saved.Epoch != prior.Epoch {
		t.Error("failed update changed the prior auto mirror")
	}
	update.Definition = fixed.Definition
	must(t, save(update))
	saved, err = mirrors.Parent(ctx, auto.Task.ID)
	must(t, err)
	if saved.Definition.AutoParallel || saved.Definition.MaxParallel != 16 || saved.Epoch != update.Epoch {
		t.Fatal("valid fixed 16 mirror did not survive SQLite reload")
	}
	for _, fields := range []string{`"max_parallel":"auto","max_parallel":16`, `"MAX_PARALLEL":"auto"`} {
		bad := bytes.Replace(saved.Definition.Document, []byte(`"max_parallel":16`), []byte(fields), 1)
		mirrors.execFixture(t, ctx, "UPDATE workflows SET spec_json=?,spec_digest=? WHERE id=?", string(bad), record.Digest(bad), auto.Task.ID)
		if _, err := mirrors.Parent(ctx, auto.Task.ID); !ports.Is(err, ports.ErrStateCorrupt) {
			t.Errorf("SQLite accepted ambiguous stored field %s: %v", fields, err)
		}
	}
}
