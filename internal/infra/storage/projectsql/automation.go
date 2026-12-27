package projectsql

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func readDocument[T any](row Row) (T, error) {
	var doc string
	if err := row.Scan(&doc); err != nil {
		var zero T
		return zero, notFound(err)
	}
	return record.Decode[T](doc)
}

func (t *transaction) TriggerVersion(project ports.ProjectID, rule string, version int64) (ports.TriggerVersion, error) {
	if version == 0 {
		return readDocument[ports.TriggerVersion](t.row(`SELECT document FROM collab_trigger_versions
			WHERE project=$1 AND rule=$2 ORDER BY version DESC LIMIT 1`, project, rule))
	}
	return readDocument[ports.TriggerVersion](t.row(`SELECT document FROM collab_trigger_versions
		WHERE project=$1 AND rule=$2 AND version=$3`, project, rule, version))
}

func (t *transaction) TriggerRules(project ports.ProjectID, after string, limit int) ([]ports.TriggerRule, error) {
	return collect(t, func(row Row) (ports.TriggerRule, error) {
		v, err := readDocument[ports.TriggerVersion](row)
		return v.Rule, err
	}, `SELECT r.document FROM collab_trigger_versions r
		WHERE r.project=$1 AND r.rule>$2 AND r.version=(SELECT MAX(v.version)
		FROM collab_trigger_versions v WHERE v.project=r.project AND v.rule=r.rule)
		ORDER BY r.rule LIMIT $3`, project, after, limit)
}

func (t *transaction) TriggerRecord(id ports.RequestKey) (ports.TriggerRecord, error) {
	return readDocument[ports.TriggerRecord](t.row("SELECT document FROM collab_trigger_deliveries WHERE id=$1", id))
}

func (t *transaction) UpdateTriggerRecord(d ports.TriggerRecord) error {
	doc, err := record.JSON(d)
	if err != nil {
		return err
	}
	return t.one(ports.ErrNotFound, "UPDATE collab_trigger_deliveries SET state=$1,lease_until=$2,document=$3,recipient=$4 WHERE id=$5",
		d.Receipt.State, d.LeaseUntil.UnixMilli(), doc, d.Receipt.Recipient, d.Receipt.ID)
}

func (t *transaction) RecentTriggers(project ports.ProjectID, rule string, limit int) ([]ports.TriggerReceipt, error) {
	scan := func(row Row) (ports.TriggerReceipt, error) {
		d, err := readDocument[ports.TriggerRecord](row)
		return d.Receipt, err
	}
	return collect(t, scan, `SELECT document FROM collab_trigger_deliveries WHERE project=$1 AND rule=$2 ORDER BY position DESC LIMIT $3`,
		project, rule, limit)
}

func (t *transaction) VCSIntent(id ports.RequestKey) (ports.VCSIntent, error) {
	return readDocument[ports.VCSIntent](t.row("SELECT document FROM collab_vcs_intents WHERE id=$1", id))
}

func (t *transaction) UpdateVCSIntent(d ports.VCSIntent) error {
	doc, err := record.JSON(d)
	if err != nil {
		return err
	}
	return t.one(ports.ErrNotFound, "UPDATE collab_vcs_intents SET state=$1,lease_until=$2,document=$3,effect_key=$4 WHERE id=$5",
		d.Receipt.State, d.LeaseUntil.UnixMilli(), doc, d.EffectKey, d.Receipt.ID)
}

func (t *transaction) VCSReceipts(issue ports.IssueID, limit int) ([]ports.VCSReceipt, error) {
	return collect(t, func(row Row) (ports.VCSReceipt, error) {
		d, err := readDocument[ports.VCSIntent](row)
		return d.Receipt, err
	}, `SELECT document FROM collab_vcs_intents WHERE issue=$1 ORDER BY position DESC LIMIT $2`, issue, limit)
}

func (t *transaction) WakeupReceipts(actor ports.PrincipalID, limit int) ([]ports.TriggerReceipt, error) {
	return collect(t, func(row Row) (ports.TriggerReceipt, error) {
		d, err := readDocument[ports.TriggerRecord](row)
		return d.Receipt, err
	}, `SELECT document FROM collab_trigger_deliveries WHERE recipient=$1 ORDER BY position DESC LIMIT $2`, actor, limit)
}
