package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestControllerWorkflowUpgrade(t *testing.T) {
	ctx := t.Context()
	c := &Controller{
		Path: filepath.Join(t.TempDir(), "controller.db"), Cluster: "fixture", Codec: fixtureCodec{},
		Policy: ports.JSONDocument(`{"nodes":{"east":{"capacity":1,"token_sha256":"fixture"}}}`),
	}
	must(t, c.validate())
	// Recreate the v1 controller with a durable drain and a standalone receipt.
	must(t, initialize(ctx, c.Path, true, func(tx *sql.Tx, _ int) error {
		if _, err := tx.ExecContext(ctx, controllerDDL+ingressDDL+record.BoardNotificationDDL); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO controller_meta VALUES(1,?,?,1)", c.Cluster, c.digest); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO nodes(id) VALUES('east')"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO receipts VALUES('fixture','submit','existing','digest',?)", []byte("original")); err != nil {
			return err
		}
		return setVersion(ctx, tx, 1)
	}))
	if err := c.Open(ctx); !record.Is(err, ports.ErrClusterSchemaMismatch) {
		t.Fatalf("startup accepted old schema: %v", err)
	}
	foreign := *c
	foreign.Cluster = "another"
	if _, err := foreign.Initialize(ctx); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("upgraded another authority: %v", err)
	}
	_, err := c.Initialize(ctx)
	must(t, err)
	_, err = c.Initialize(ctx)
	must(t, err)
	must(t, c.Open(ctx))
	t.Cleanup(func() { must(t, c.Close()) })
	view, err := c.RuntimeInventory(ctx)
	must(t, err)
	if !view.Draining {
		t.Fatal("upgrade reopened admission")
	}
	must(t, c.transaction(ctx, false, func(tx controllerTx) error {
		var data string
		if err := tx.QueryRowContext(ctx, "SELECT data FROM receipts WHERE principal='fixture' AND operation='submit' AND key='existing'").Scan(&data); err != nil {
			return err
		}
		if data != "original" {
			t.Fatalf("lost receipt: %q", data)
		}
		return nil
	}))
}
