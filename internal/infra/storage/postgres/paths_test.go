package postgres

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
	"github.com/jackc/pgx/v5/pgtype"
)

// Supply the selected PostgreSQL columns in text format to the production
// scanners even on workers without an isolated server.
type scopeRow map[int]string

func (row scopeRow) Scan(dest ...any) error {
	types := pgtype.NewMap()
	for i, raw := range row {
		if err := types.Scan(pgtype.TextOID, pgtype.TextFormatCode, []byte(raw), dest[i]); err != nil {
			return err
		}
	}
	return nil
}

func checkStoredScopes(t *testing.T, spec ports.FrozenSpec) {
	t.Helper()
	w := spec.Contract
	if w.ExpectedWritePaths == nil || *w.ExpectedWritePaths == nil || len(*w.ExpectedWritePaths) != 0 ||
		w.ExpectedReadPaths == nil || !slices.Equal(*w.ExpectedReadPaths, []string{"src/x"}) {
		t.Fatal("PostgreSQL task declarations lost")
	}
}

func TestExpectedPathsScanners(t *testing.T) {
	s := Store{Codec: fixtureCodec{}, Cluster: "fixture"}
	p, _, err := record.NewParentForStore(s.Codec, parentfixture.PathAdmission(t, true), "cluster", s.Cluster)
	if err != nil {
		t.Fatal(err)
	}
	parentfixture.CheckPaths(t, p.Definition, p.Definition)
	saved, err := s.scanParent(scopeRow{0: string(p.Task.ID), 1: "fixture", 2: string(p.SpecDoc), 3: string(p.SpecDigest), 4: string(p.Document)})
	if err != nil {
		t.Fatal(err)
	}
	parentfixture.CheckPaths(t, saved.Definition, p.Definition)
	spec := p.Definition.Children[0].Spec
	frozen, err := json.Marshal(map[string]json.RawMessage{"document": spec.Document})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.scanTask(scopeRow{9: string(spec.Base), 10: string(spec.Digest), 12: string(frozen)})
	if err != nil {
		t.Fatal(err)
	}
	checkStoredScopes(t, got.Spec)
}

func TestExpectedPathsPostgres(t *testing.T) {
	s, ctx := testAuthority(t)
	p, err := s.CreateParent(ctx, parentfixture.PathAdmission(t, true))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := s.Parent(ctx, p.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	parentfixture.CheckPaths(t, saved.Definition, p.Definition)
	a := fixtureAdmission("paths-task", "task-00000000000000000000000000000001")

	a.Frozen.Spec = saved.Definition.Children[0].Spec
	if _, err = s.AdmitCommand(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, err := s.ClusterTask(ctx, a.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkStoredScopes(t, got.Spec)
}
