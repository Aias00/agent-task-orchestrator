package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func migrationFileDigest(ctx context.Context, path string, dst io.Writer) (ports.SHA256, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", contract.Error(ports.ErrUsage, nil)
	}
	h := sha256.New()
	if dst != nil {
		dst = io.MultiWriter(h, dst)
	} else {
		dst = h
	}
	_, err = io.Copy(dst, migrationReader{ctx, f})
	return ports.SHA256(hex.EncodeToString(h.Sum(nil))), err
}

type migrationReader struct {
	ctx context.Context
	src io.Reader
}

func (r migrationReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// Capture the main file and committed WAL in private storage. A second pass
// detects writes or checkpoints during capture. The original SQLite files
// are opened only as regular byte streams, so no lock or SHM file is created.
func captureMigrationSQLite(ctx context.Context, src, dst string) error {
	saved := make(map[string]ports.SHA256, 2)
	for _, suffix := range []string{"", "-wal"} {
		target, err := os.OpenFile(dst+suffix, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		hash, err := migrationFileDigest(ctx, src+suffix, target)
		closeErr := target.Close()
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			if err := os.Remove(dst + suffix); err != nil {
				return err
			}
			continue
		}
		if err := errors.Join(err, closeErr); err != nil {
			return err
		}
		saved[suffix] = hash
	}
	for _, suffix := range []string{"", "-wal"} {
		actual, err := migrationFileDigest(ctx, src+suffix, nil)
		if suffix != "" && errors.Is(err, os.ErrNotExist) && saved[suffix] == "" {
			continue
		}
		if err != nil || actual != saved[suffix] {
			return migrationError(ports.ErrBusy, "A SQLite source changed while capturing its offline snapshot.")
		}
	}
	// A hot rollback journal requires recovery by the original SQLite host.
	if info, err := os.Lstat(src + "-journal"); err == nil && info.Size() != 0 {
		return migrationError(ports.ErrBusy, "Recover the SQLite rollback journal on the original authority before copying.")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func syncMigrationDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func writeMigrationJSON(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return platform.WriteAtomicFile(path, append(raw, '\n'), true)
}

func (j *migrationJob) migrate(ctx context.Context, tmp string) (ControlMigrationReport, error) {
	target := j.plan.Target.Directory
	if _, err := os.Lstat(target); err == nil {
		saved, err := j.readManifest()
		if err != nil {
			return j.report, err
		}
		if saved.State == "prepared" && j.targetPG != nil {
			return j.finishPostgres(ctx, saved)
		}
		return j.verifyTarget(ctx, tmp, saved)
	} else if !errors.Is(err, os.ErrNotExist) {
		return j.report, err
	}

	if j.targetPG != nil {
		if _, initialized, err := postgres.MigrationDatabase(ctx, j.targetPG); err != nil {
			return j.report, err
		} else if initialized {
			return j.report, migrationError(ports.ErrBindingChanged, "The PostgreSQL target already contains an ATO authority.")
		}
	}

	staging, err := os.MkdirTemp(filepath.Dir(target), ".ato-migration-")
	if err != nil {
		return j.report, err
	}
	defer os.RemoveAll(staging)
	saved := j.report
	if j.targetPG != nil {
		archive := filepath.Join(staging, "controller.dump")
		source := saved.Source[j.plan.Source.ID+"/controller"]
		if err := postgres.DumpControlMigration(ctx, j.sourceDSN, archive, postgres.MigrationHasCollaboration(source)); err != nil {
			return saved, err
		}
		if err := os.Chmod(archive, 0600); err != nil {
			return saved, err
		}
		if saved.Archive, err = migrationFileDigest(ctx, archive, nil); err != nil {
			return saved, err
		}
		after, err := postgres.InspectControlMigration(ctx, j.sourcePG)
		if err != nil || after.Digest != source.Digest || len(after.Blockers) != 0 {
			return saved, migrationError(ports.ErrStaleRequest, "The PostgreSQL source changed during the archive.")
		}
		saved.State = "prepared"
	} else {
		if err := j.copySQLiteTarget(ctx, staging); err != nil {
			return saved, err
		}
		if saved.Target, err = j.inspectTarget(ctx, tmp, staging); err != nil {
			return saved, err
		}
		if err := j.reconcileSQLite(saved); err != nil {
			return saved, err
		}
		saved.State = "ready"
	}
	if err := j.verifySources(ctx, tmp); err != nil {
		return saved, err
	}
	if err := ctx.Err(); err != nil {
		return saved, err
	}
	if err := writeMigrationJSON(filepath.Join(staging, controlMigrationManifest), saved); err != nil {
		return saved, err
	}
	if err := renameMigrationDirectory(staging, target); err != nil {
		return saved, migrationError(ports.ErrBindingChanged, "Could not publish the candidate at an unused target directory.")
	}
	if err := syncMigrationDirectory(filepath.Dir(target)); err != nil {
		return saved, err
	}
	if j.targetPG != nil {
		return j.finishPostgres(ctx, saved)
	}
	return saved, nil
}

func (j *migrationJob) verifySources(ctx context.Context, tmp string) error {
	if home := j.plan.Source.Home; home != "" {
		l, err := migrationExecutionLayout(layoutForHome(home))
		if err != nil || effectiveExecutionRoot(l) != j.execution {
			return migrationError(ports.ErrStaleRequest, "The source execution directory changed during migration.")
		}
		settings, err := migrationSettings(l)
		if err != nil || settingsDigest(settings) != j.report.SettingsSHA {
			return migrationError(ports.ErrStaleRequest, "The source host settings changed during migration.")
		}
	}
	for _, f := range j.files {
		if f.copy == "" {
			if _, err := os.Lstat(f.path); !errors.Is(err, os.ErrNotExist) {
				return migrationError(ports.ErrStaleRequest, "A source ledger appeared during migration: "+f.key)
			}
			continue
		}
		dest := filepath.Join(tmp, "recheck-"+filepath.Base(f.copy))
		if err := captureMigrationSQLite(ctx, f.path, dest); err != nil {
			return err
		}
		observed, err := sqlite.InspectMigrationLedger(ctx, dest, f.role)
		if err != nil || observed.Digest != j.report.Source[f.key].Digest {
			return migrationError(ports.ErrStaleRequest, "Source changed during migration: "+f.key)
		}
	}
	return nil
}

func (j *migrationJob) copySQLiteTarget(ctx context.Context, root string) error {
	s := j.plan.Source
	if s.Kind == "desktop" {
		return j.migrateDesktop(ctx, root)
	}
	path := filepath.Join(root, "controller.db")
	if s.Home != "" {
		layout := layoutForHome(filepath.Join(root, "data"))
		if err := j.copyMigrationHome(ctx, s.ID, layout); err != nil {
			return err
		}
		if err := writeMigrationJSON(filepath.Join(layout.StateRoot, migrationExecutionRootFile), j.execution); err != nil {
			return err
		}
		path = layout.controllerPath()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := sqlite.BackupLedger(ctx, j.sourceFile(s.ID+"/controller"), path); err != nil {
		return err
	}
	if err := sqlite.UpgradeMigratedController(ctx, path); err != nil {
		return err
	}
	return sqlite.WriteMigrationLinks(ctx, path, j.links())
}

func (j *migrationJob) copyMigrationHome(ctx context.Context, id string, l Layout) error {
	for _, item := range []struct{ role, path string }{
		{"tasks", l.TasksDB}, {"workflows", sqlite.ParentPath(l.TasksDB)}, {"requests", l.RequestsDB},
		{"projects", sqlite.ProjectPath(l.TasksDB)}, {"node", l.NodeJournalDB},
	} {
		src := j.sourceFile(id + "/" + item.role)
		if src == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(item.path), 0700); err != nil {
			return err
		}
		if err := sqlite.BackupLedger(ctx, src, item.path); err != nil {
			return err
		}
	}
	if j.settings != nil {
		if err := platform.WriteAtomicFile(filepath.Join(l.StateRoot, "settings.json"), j.settings, true); err != nil {
			return migrationError(ports.ErrInvalidServerConfig, "Could not preserve the source host settings in the private candidate.")
		}
	}
	return nil
}

func migrationSettings(l Layout) ([]byte, error) {
	f, err := openOwnedSettings(filepath.Join(l.StateRoot, "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := platform.ReadRegular(f, 4<<20)
	if err != nil {
		return nil, err
	}
	_, err = decodeSettings(raw)
	return raw, err
}

func settingsDigest(raw []byte) ports.SHA256 {
	if raw == nil {
		return ""
	}
	return contract.SHA256(raw)
}

func effectiveExecutionRoot(l Layout) string {
	if l.executionRoot != "" {
		return l.executionRoot
	}
	return l.StateRoot
}

func (j *migrationJob) inspectHomeFiles(home string) error {
	l, err := migrationExecutionLayout(layoutForHome(home))
	if err != nil {
		return migrationError(ports.ErrBindingChanged, "Could not validate the source execution directory binding.")
	}
	j.execution = effectiveExecutionRoot(l)
	j.report.ExecutionSHA = contract.SHA256([]byte(j.execution))
	j.settings, err = migrationSettings(l)
	if err != nil {
		return migrationError(ports.ErrInvalidServerConfig, "Could not validate the source host settings.")
	}
	j.report.SettingsSHA = settingsDigest(j.settings)
	return nil
}

func checkMigrationTargetIdle(target map[string]record.MigrationLedger) error {
	for key, ledger := range target {
		if len(ledger.Blockers) != 0 {
			return migrationError(ports.ErrBusy, "A target ledger contains an unresolved migration blocker: "+key)
		}
	}
	return nil
}

func (j *migrationJob) reconcileSQLite(saved ControlMigrationReport) error {
	if err := checkMigrationTargetIdle(saved.Target); err != nil {
		return err
	}
	for _, kind := range []string{"controller", "tasks", "requests", "workflows", "projects", "node"} {
		if source, ok := saved.Source[j.plan.Source.ID+"/"+kind]; ok {
			if kind == "controller" {
				want, err := migrationLinkUnion(source.Links, j.links())
				if err != nil || !sameMigrationLinks(want, saved.Target[kind].Links) {
					return migrationError(ports.ErrBindingChanged, "The candidate does not preserve the historical address mappings.")
				}
				source.Tables = withoutMigrationLinkTables(source.Tables, "")
			}
			if j.plan.Source.Kind == "desktop" && kind == "workflows" {
				// The execution copy now has a node binding. The authoritative
				// graph and its source digest are checked during import.
				continue
			}
			if j.plan.Source.Kind == "desktop" && kind == "tasks" {
				// The historical drain record lives in the controller. Its
				// active drain bit moves to controller_meta at cutover.
				source.Tables = maps.Clone(source.Tables)
				history := saved.Target["controller"].Tables["legacy_runtime_maintenance"]
				if old, present := source.Tables["runtime_maintenance"]; present && old != history {
					return migrationError(ports.ErrStateCorrupt, "The historical maintenance record did not transfer to the controller.")
				}
				delete(source.Tables, "runtime_maintenance")
			}
			if j.plan.Source.Kind == "desktop" && (kind == "tasks" || kind == "requests") {
				for _, table := range []string{"task_history", "lifecycle_ingress"} {
					if history, exists := source.Tables[table]; exists && history != saved.Target["controller"].Tables[table] {
						return migrationError(ports.ErrStateCorrupt, "Historical receipts differ in table "+table+".")
					}
				}
			}
			if err := assertCopiedTables(source, saved.Target[kind]); err != nil {
				return err
			}
		}
	}
	return nil
}

func withoutMigrationLinkTables(tables map[string]record.MigrationTable, prefix string) map[string]record.MigrationTable {
	copy := maps.Clone(tables)
	delete(copy, prefix+"legacy_task_links")
	delete(copy, prefix+"legacy_link_sources")
	return copy
}

func sameMigrationLinks(a, b record.MigrationLinks) bool {
	return maps.EqualFunc(a, b, maps.Equal[map[ports.TaskID]ports.TaskID, map[ports.TaskID]ports.TaskID])
}

func migrationLinkUnion(old, additions record.MigrationLinks) (record.MigrationLinks, error) {
	out := make(record.MigrationLinks, len(old)+len(additions))
	for source, links := range old {
		out[source] = maps.Clone(links)
	}
	for source, links := range additions {
		if out[source] == nil {
			out[source] = make(map[ports.TaskID]ports.TaskID)
		}
		for old, task := range links {
			if existing, ok := out[source][old]; ok && existing != task {
				return nil, migrationError(ports.ErrTaskIDCollision, "A migration address conflicts with an existing historical address.")
			}
			out[source][old] = task
		}
	}
	return out, nil
}

func (j *migrationJob) finishPostgres(ctx context.Context, saved ControlMigrationReport) (ControlMigrationReport, error) {
	root := j.plan.Target.Directory
	archive := filepath.Join(root, "controller.dump")
	digest, err := migrationFileDigest(ctx, archive, nil)
	if err != nil || digest != saved.Archive {
		return saved, migrationError(ports.ErrStateCorrupt, "The PostgreSQL archive is missing or differs from its recorded digest.")
	}
	_, initialized, err := postgres.MigrationDatabase(ctx, j.targetPG)
	if err != nil {
		return saved, err
	}
	if !initialized {
		if err := postgres.RestoreControlMigration(ctx, j.targetDSN, archive); err != nil {
			return saved, err
		}
	}
	ledger, err := postgres.InspectControlMigration(ctx, j.targetPG)
	if err != nil {
		return saved, err
	}
	source := saved.Source[j.plan.Source.ID+"/controller"]
	want, err := migrationLinkUnion(source.Links, j.links())
	if err != nil {
		return saved, err
	}
	const schema = "ato_cluster."
	matchesSource := sameMigrationLinks(source.Links, ledger.Links) && (source.Links == nil) == (ledger.Links == nil)
	matchesUnion := sameMigrationLinks(want, ledger.Links)
	if (!matchesSource && !matchesUnion) || !maps.Equal(withoutMigrationLinkTables(source.Tables, schema), withoutMigrationLinkTables(ledger.Tables, schema)) ||
		len(ledger.Blockers) != 0 || ledger.Binding != source.Binding || ledger.Schema != source.Schema {
		return saved, migrationError(ports.ErrStaleRequest, "The PostgreSQL target differs from the prepared authority. Preserve it and inspect the divergence.")
	}
	if !matchesUnion {
		if err := postgres.WriteMigrationLinks(ctx, j.targetPG, j.links()); err != nil {
			return saved, err
		}
	}
	ledger, err = postgres.InspectControlMigration(ctx, j.targetPG)
	if err != nil {
		return saved, err
	}
	if !sameMigrationLinks(want, ledger.Links) || !maps.Equal(withoutMigrationLinkTables(source.Tables, schema), withoutMigrationLinkTables(ledger.Tables, schema)) ||
		len(ledger.Blockers) != 0 || ledger.Binding != source.Binding || ledger.Schema != source.Schema {
		return saved, migrationError(ports.ErrStaleRequest, "The PostgreSQL target changed during historical address reconciliation.")
	}
	saved.Target = map[string]record.MigrationLedger{"controller": ledger}
	saved.State = "ready"
	if err := writeMigrationJSON(filepath.Join(root, controlMigrationManifest), saved); err != nil {
		return saved, err
	}
	return saved, nil
}
