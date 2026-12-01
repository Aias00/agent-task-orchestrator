package projectsql

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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

func (t *transaction) InsertTriggerVersion(v ports.TriggerVersion) error {
	doc, err := record.JSON(v)
	if err != nil {
		return err
	}
	return t.exec(`INSERT INTO collab_trigger_versions(project,rule,version,document) VALUES($1,$2,$3,$4)`,
		v.Rule.Project, v.Rule.ID, v.Rule.Version, doc)
}

func (t *transaction) TriggerRecord(id ports.RequestKey) (ports.TriggerRecord, error) {
	return readDocument[ports.TriggerRecord](t.row("SELECT document FROM collab_trigger_deliveries WHERE id=$1", id))
}

func (t *transaction) InsertTriggerRecord(d ports.TriggerRecord) error {
	doc, err := record.JSON(d)
	if err != nil {
		return err
	}
	position, err := t.nextPosition()
	if err != nil {
		return err
	}
	r := d.Receipt
	return t.exec(`INSERT INTO collab_trigger_deliveries(id,project,rule,version,position,at_ms,state,lease_until,document)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, r.ID, r.Project, r.Rule, r.Version, position, r.At.UnixMilli(), r.State, d.LeaseUntil.UnixMilli(), doc)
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

func (t *transaction) MergeableTrigger(project ports.ProjectID, rule string, version int64, target ports.TriggerMergeTarget,
	since, through time.Time) (ports.RequestKey, error) {
	states := "state='accepted'"
	if target.Root != "" {
		states = "state IN ('pending','in_flight','unknown')"
	}
	prior, err := readDocument[ports.TriggerRecord](t.row(`SELECT document FROM collab_trigger_deliveries
		WHERE project=$1 AND rule=$2 AND version=$3 AND at_ms BETWEEN $4 AND $5 AND recipient=$6 AND `+states+`
		ORDER BY position DESC LIMIT 1`, project, rule, version, since.UnixMilli(), through.UnixMilli(), target.Recipient))
	if record.Is(err, ports.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	r := prior.Receipt
	if r.ID == "" || r.Project != project || r.Rule != rule || r.Version != version || r.Issue != target.Issue || r.Recipient != target.Recipient {
		return "", record.Error(ports.ErrStateCorrupt)
	}
	// Older deliveries omit MergeRoot. Their stored rule version already
	// identifies the frozen target.
	if prior.MergeRoot != "" && prior.MergeRoot != target.Root {
		return "", nil
	}
	return r.ID, nil
}

func (t *transaction) ReadyTriggers(limit int) ([]ports.RequestKey, error) {
	now, err := t.Now()
	if err != nil {
		return nil, err
	}
	return collect(t, func(row Row) (key ports.RequestKey, err error) {
		err = row.Scan(&key)
		return
	}, `SELECT id FROM collab_trigger_deliveries WHERE (state IN ('pending','in_flight') OR (state='unknown' AND lease_until>0)) AND lease_until <= $1
		AND EXISTS (SELECT 1 FROM collab_meta WHERE mode IN ('active','draining')) ORDER BY position LIMIT $2`, now.UnixMilli(), limit)
}

func (t *transaction) VCSIntent(id ports.RequestKey) (ports.VCSIntent, error) {
	return readDocument[ports.VCSIntent](t.row("SELECT document FROM collab_vcs_intents WHERE id=$1", id))
}

func (t *transaction) InsertVCSIntent(d ports.VCSIntent) error {
	doc, err := record.JSON(d)
	if err != nil {
		return err
	}
	position, err := t.nextPosition()
	if err != nil {
		return err
	}
	return t.exec(`INSERT INTO collab_vcs_intents(id,issue,position,state,lease_until,document,effect_key) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		d.Receipt.ID, d.Receipt.Subject.Issue, position, d.Receipt.State, d.LeaseUntil.UnixMilli(), doc, d.EffectKey)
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

func (t *transaction) VCSEffect(key ports.SHA256) (id ports.RequestKey, err error) {
	err = t.row("SELECT id FROM collab_vcs_intents WHERE effect_key=$1", key).Scan(&id)
	if missing(err) {
		err = nil
	}
	return
}
