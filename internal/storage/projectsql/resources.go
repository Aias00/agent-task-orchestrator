package projectsql

import (
	"context"
	_ "embed"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

//go:embed resources.sql
var ResourcesSchema string

func UpgradeResources(ctx context.Context, db Executor, control ports.TaskControl) error {
	if err := lockWrites(ctx, db); err != nil {
		return err
	}
	var version int
	var binding ports.TaskControl
	if err := db.QueryRow(ctx, "SELECT version,authority,control_id FROM collab_meta WHERE singleton=1").
		Scan(&version, &binding.Authority, &binding.ID); err != nil {
		return err
	}
	if binding != control {
		return record.Error(ports.ErrBindingChanged)
	}
	switch version {
	case 1:
		if _, err := db.Exec(ctx, ResourcesSchema); err != nil {
			return err
		}
		_, err := db.Exec(ctx, "UPDATE collab_meta SET version=$1 WHERE singleton=1", ports.ProjectSchemaVersion)
		return err
	case ports.ProjectSchemaVersion:
		return nil
	default:
		return record.Error(ports.ErrUnsupportedVersion)
	}
}

func scanResource(row Row) (out ports.StoredProjectResource, err error) {
	var raw string
	var revoked int
	if err := row.Scan(&raw, &revoked); err != nil {
		return out, notFound(err)
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return out, record.Error(ports.ErrStateCorrupt)
	}
	out.Summary.Revoked = revoked != 0
	return out, nil
}

func (t *transaction) Resource(project ports.ProjectID, id ports.ProjectResourceID) (ports.StoredProjectResource, error) {
	return scanResource(t.row("SELECT summary,revoked FROM collab_resources WHERE project=$1 AND id=$2", project, id))
}

func (t *transaction) Resources(project ports.ProjectID, after ports.ProjectResourceID, limit int) ([]ports.StoredProjectResource, error) {
	return collect(t, scanResource, `SELECT summary,revoked FROM collab_resources WHERE project=$1 AND position > COALESCE(
		(SELECT position FROM collab_resources WHERE project=$1 AND id=$2), 0) ORDER BY position LIMIT $3`, project, after, limit)
}

func (t *transaction) ResourceEntries(id ports.ProjectResourceID) ([]ports.SnapshotEntry, error) {
	var raw string
	if err := t.row("SELECT entries FROM collab_resources WHERE id=$1", id).Scan(&raw); err != nil {
		return nil, notFound(err)
	}
	var out []ports.SnapshotEntry
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, record.Error(ports.ErrStateCorrupt)
	}
	return out, nil
}

func (t *transaction) InsertResource(resource ports.StoredProjectResource, entries []ports.SnapshotEntry) error {
	summary, err := json.Marshal(resource)
	if err != nil {
		return err
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	position, err := t.nextPosition()
	if err != nil {
		return err
	}
	return t.exec("INSERT INTO collab_resources(id,project,position,summary,entries) VALUES($1,$2,$3,$4,$5)",
		resource.Summary.ID, resource.Summary.Project, position, string(summary), string(data))
}

func (t *transaction) RevokeResource(id ports.ProjectResourceID) error {
	return t.one(ports.ErrNotFound, "UPDATE collab_resources SET revoked=1,entries='null' WHERE id=$1", id)
}
