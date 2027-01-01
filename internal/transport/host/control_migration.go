package host

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ControlMigrationPlan struct {
	Version int                    `json:"version"`
	Source  ControlMigrationSource `json:"source"`
	Nodes   []ControlMigrationNode `json:"nodes,omitempty"`
	Target  ControlMigrationTarget `json:"target"`
}

type ControlMigrationSource struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Home   string `json:"home,omitempty"`
	SQLite string `json:"sqlite,omitempty"`
	DSNEnv string `json:"dsn_env,omitempty"`
}

type ControlMigrationNode struct {
	ID   string `json:"id"`
	Home string `json:"home"`
}

type ControlMigrationTarget struct {
	Directory string `json:"directory"`
	DSNEnv    string `json:"dsn_env,omitempty"`
}

type ControlMigrationMapping struct {
	Source  string            `json:"source"`
	Old     ports.TaskID      `json:"old_id"`
	Task    ports.TaskID      `json:"task_id"`
	Parent  ports.TaskID      `json:"parent_id,omitempty"`
	Owner   ports.PrincipalID `json:"owner,omitempty"`
	Replica bool              `json:"replica,omitempty"`
}

type ControlMigrationReport struct {
	Version      int                               `json:"version"`
	State        string                            `json:"state"`
	Kind         string                            `json:"kind"`
	PlanSHA256   ports.SHA256                      `json:"plan_sha256"`
	SourceSHA256 ports.SHA256                      `json:"source_sha256"`
	Source       map[string]record.MigrationLedger `json:"source"`
	Target       map[string]record.MigrationLedger `json:"target,omitempty"`
	Mappings     []ControlMigrationMapping         `json:"mappings,omitempty"`
	Blockers     []record.MigrationBlocker         `json:"blockers,omitempty"`
	Database     string                            `json:"database,omitempty"`
	DatabaseSHA  ports.SHA256                      `json:"database_binding_sha256,omitempty"`
	Archive      ports.SHA256                      `json:"archive_sha256,omitempty"`
	SettingsSHA  ports.SHA256                      `json:"settings_sha256,omitempty"`
	ExecutionSHA ports.SHA256                      `json:"execution_root_sha256,omitempty"`
}

const controlMigrationManifest = "migration.json"

type migrationFile struct {
	key, role, path, copy string
}

type migrationJob struct {
	plan      ControlMigrationPlan
	report    ControlMigrationReport
	files     []migrationFile
	sourcePG  *pgxpool.Pool
	sourceDB  string
	sourceDSN string
	targetPG  *pgxpool.Pool
	targetDSN string
	settings  []byte
	execution string
}

func ControlMigration(ctx context.Context, action string, plan ControlMigrationPlan, offline bool, expect ports.SHA256) (ControlMigrationReport, error) {
	job := &migrationJob{plan: plan}
	defer job.close()
	if err := job.validate(); err != nil {
		return job.report, err
	}
	if action != "inspect" && (!offline || action == "migrate" && !contract.ValidSHA(expect)) {
		return job.report, migrationError(ports.ErrUsage, "Mutating or certifying an offline migration requires --offline. Migrate also requires the inspected --expect digest.")
	}
	tmp, err := os.MkdirTemp("", "ato-control-inventory-")
	if err != nil {
		return job.report, migrationError(ports.ErrBusy, "Could not create the private inventory directory.")
	}
	defer os.RemoveAll(tmp)
	if err := job.inspect(ctx, tmp); err != nil {
		return job.report, err
	}
	if action == "inspect" {
		return job.report, nil
	}
	if action != "migrate" && action != "verify" && action != "rollback" {
		return job.report, contract.Error(ports.ErrUsage, nil)
	}
	if len(job.report.Blockers) > 0 {
		return job.report, migrationError(ports.ErrBusy, "The source has unresolved migration blockers. Run inspect for identities and reasons.")
	}
	if action == "migrate" && job.report.SourceSHA256 != expect {
		return job.report, migrationError(ports.ErrStaleRequest, "Source data changed since inspection. Inspect and review the new digest.")
	}
	// The lock sits outside the independently published target. Inspect never
	// opens it, or any other file for writing beside an authority.
	lease, err := (platform.Locks{}).Acquire(ctx, plan.Target.Directory+".migration.lock", true)
	if err != nil {
		return job.report, err
	}
	defer lease.Release()
	if err := job.openTargetPG(ctx); err != nil {
		return job.report, err
	}
	if action == "migrate" {
		return job.migrate(ctx, tmp)
	}
	saved, err := job.readManifest()
	if err != nil {
		return job.report, err
	}
	verified, err := job.verifyTarget(ctx, tmp, saved)
	if err != nil {
		return verified, err
	}
	if action == "rollback" {
		verified.State = "rollback_ready"
	}
	return verified, nil
}

func migrationError(code ports.ErrorCode, message string) error {
	return contract.ErrorDetail(code, nil, message)
}

func normalizedMigrationPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/"
}

func migrationPathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator))
}

func (j *migrationJob) validate() error {
	p := j.plan
	if p.Version != 1 || !contract.ValidAlias(p.Source.ID) || !normalizedMigrationPath(p.Target.Directory) ||
		p.Source.Home != "" && !normalizedMigrationPath(p.Source.Home) || p.Source.SQLite != "" && !normalizedMigrationPath(p.Source.SQLite) {
		return contract.Error(ports.ErrUsage, nil)
	}
	parent := filepath.Dir(p.Target.Directory)
	canonical, err := filepath.EvalSymlinks(parent)
	if err != nil || canonical != parent {
		return migrationError(ports.ErrUsage, "Use an existing, canonical parent directory for the migration target.")
	}
	switch p.Source.Kind {
	case "desktop":
		if p.Source.Home == "" || p.Source.SQLite != "" || p.Source.DSNEnv != "" || p.Target.DSNEnv != "" || len(p.Nodes) != 0 {
			return contract.Error(ports.ErrUsage, nil)
		}
	case "sqlite":
		if (p.Source.SQLite == "") == (p.Source.Home == "") || p.Source.DSNEnv != "" || p.Target.DSNEnv != "" {
			return contract.Error(ports.ErrUsage, nil)
		}
	case "postgres":
		if p.Source.Home != "" || p.Source.SQLite != "" || !contract.ValidToken(p.Source.DSNEnv) ||
			!contract.ValidToken(p.Target.DSNEnv) || p.Source.DSNEnv == p.Target.DSNEnv {
			return contract.Error(ports.ErrUsage, nil)
		}
	default:
		return contract.Error(ports.ErrUsage, nil)
	}
	paths := []string{p.Source.Home, p.Source.SQLite}
	ids := map[string]bool{p.Source.ID: true}
	for _, n := range p.Nodes {
		if !contract.ValidAlias(n.ID) || ids[n.ID] || !normalizedMigrationPath(n.Home) {
			return contract.Error(ports.ErrUsage, nil)
		}
		ids[n.ID] = true
		paths = append(paths, n.Home)
	}
	for _, source := range paths {
		if source == "" {
			continue
		}
		canonical, err := filepath.EvalSymlinks(source)
		if err != nil || canonical != source || migrationPathsOverlap(source, p.Target.Directory) {
			return migrationError(ports.ErrUsage, "Use canonical source paths and a target outside every source.")
		}
	}
	j.report = ControlMigrationReport{Version: 1, Kind: p.Source.Kind, State: "inspected", Source: make(map[string]record.MigrationLedger)}
	j.report.PlanSHA256, err = record.MigrationDigest(p)
	return err
}

func (j *migrationJob) close() {
	if j.sourcePG != nil {
		j.sourcePG.Close()
	}
	if j.targetPG != nil {
		j.targetPG.Close()
	}
}

func openMigrationPG(ctx context.Context, variable string) (string, *pgxpool.Pool, error) {
	dsn := os.Getenv(variable)
	if dsn == "" {
		return "", nil, migrationError(ports.ErrInvalidServerConfig, "A migration DSN environment variable is unset.")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || cfg.ConnConfig.Database == "" {
		return "", nil, migrationError(ports.ErrInvalidServerConfig, "A migration DSN is invalid.")
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return "", nil, contract.Error(ports.ErrClusterUnavailable, nil)
	}
	return dsn, pool, nil
}

func (j *migrationJob) openTargetPG(ctx context.Context) error {
	if j.plan.Source.Kind != "postgres" {
		return nil
	}
	dsn, pool, err := openMigrationPG(ctx, j.plan.Target.DSNEnv)
	if err != nil {
		return err
	}
	j.targetDSN, j.targetPG = dsn, pool
	db, _, err := postgres.MigrationDatabase(ctx, pool)
	if err != nil {
		return err
	}
	if db == j.sourceDB {
		return migrationError(ports.ErrBindingChanged, "PostgreSQL migration requires a dedicated target database with a different database name.")
	}
	j.report.Database = db
	address := pool.Config().ConnConfig
	j.report.DatabaseSHA, err = contract.Digest([]any{db, address.Host, address.Port})
	return err
}

func (j *migrationJob) inspect(ctx context.Context, tmp string) error {
	s := j.plan.Source
	switch s.Kind {
	case "desktop":
		if err := j.captureHome(ctx, tmp, s.ID, layoutForHome(s.Home), false); err != nil {
			return err
		}
		if err := j.attributeDesktopTasks(ctx, s.ID); err != nil {
			return err
		}
	case "sqlite":
		path := s.SQLite
		if s.Home != "" {
			layout := layoutForHome(s.Home)
			path = layout.controllerPath()
			if err := j.captureHome(ctx, tmp, s.ID, layout, true); err != nil {
				return err
			}
		}
		if err := j.capture(ctx, tmp, s.ID+"/controller", "controller", path, false); err != nil {
			return err
		}
	case "postgres":
		dsn, pool, err := openMigrationPG(ctx, s.DSNEnv)
		if err != nil {
			return err
		}
		j.sourceDSN, j.sourcePG = dsn, pool
		j.sourceDB, _, err = postgres.MigrationDatabase(ctx, pool)
		if err != nil {
			return err
		}
		ledger, err := postgres.InspectControlMigration(ctx, pool)
		if err != nil {
			return err
		}
		j.addLedger(s.ID+"/controller", ledger)
	}
	for _, n := range j.plan.Nodes {
		if err := j.captureHome(ctx, tmp, n.ID, layoutForHome(n.Home), true); err != nil {
			return err
		}
	}
	if s.Home != "" {
		if err := j.inspectHomeFiles(s.Home); err != nil {
			return err
		}
	}
	j.mapTasks()
	slices.SortFunc(j.report.Blockers, func(a, b record.MigrationBlocker) int {
		if order := cmp.Compare(a.Kind, b.Kind); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	var err error
	j.report.SourceSHA256, err = record.MigrationDigest([]any{j.report.Source, j.report.SettingsSHA, j.report.ExecutionSHA})
	return err
}

func (j *migrationJob) attributeDesktopTasks(ctx context.Context, id string) error {
	owners := map[ports.TaskID]ports.PrincipalID{}
	if requests := j.sourceFile(id + "/requests"); requests != "" {
		var err error
		owners, err = sqlite.MigrationLocalOwners(ctx, requests)
		if err != nil {
			return migrationError(ports.ErrBindingChanged, "Could not uniquely establish recorded request ownership.")
		}
	}
	key := id + "/tasks"
	ledger := j.report.Source[key]
	for i := range ledger.Tasks {
		t := &ledger.Tasks[i]
		if t.Kind != ports.StandaloneTask || t.Mirror {
			continue
		}
		t.Owner = migrationLocalOwner(t.Origin, owners[t.ID])
		if t.Owner == "" {
			j.block("missing_task_owner", string(t.ID))
		}
	}
	j.report.Source[key] = ledger
	return nil
}

func (j *migrationJob) captureHome(ctx context.Context, tmp, id string, l Layout, node bool) error {
	files := []struct {
		role, path string
		optional   bool
	}{
		{"tasks", l.TasksDB, false}, {"workflows", sqlite.ParentPath(l.TasksDB), true},
		{"requests", l.RequestsDB, true}, {"projects", sqlite.ProjectPath(l.TasksDB), true},
		{"node", l.NodeJournalDB, !node},
	}
	for _, item := range files {
		if err := j.capture(ctx, tmp, id+"/"+item.role, item.role, item.path, item.optional); err != nil {
			return err
		}
	}
	return nil
}

func (j *migrationJob) capture(ctx context.Context, tmp, key, role, path string, optional bool) error {
	dst := filepath.Join(tmp, strings.ReplaceAll(key, "/", "-")+".db")
	if err := captureMigrationSQLite(ctx, path, dst); err != nil {
		if optional && errors.Is(err, os.ErrNotExist) {
			j.files = append(j.files, migrationFile{key: key, role: role, path: path})
			return nil
		}
		return migrationError(ports.ErrStateCorrupt, "Could not capture ledger "+key+". Check SQLite file and offline state.")
	}
	ledger, err := sqlite.InspectMigrationLedger(ctx, dst, role)
	if err != nil {
		return migrationError(ports.ErrStateCorrupt, "Ledger "+key+" failed schema, integrity or binding validation.")
	}
	j.files = append(j.files, migrationFile{key: key, role: role, path: path, copy: dst})
	j.addLedger(key, ledger)
	return nil
}

func (j *migrationJob) addLedger(key string, ledger record.MigrationLedger) {
	j.report.Source[key] = ledger
	for _, b := range ledger.Blockers {
		j.block(key+":"+b.Kind, b.ID)
	}
}

func (j *migrationJob) block(kind, id string) {
	j.report.Blockers = append(j.report.Blockers, record.MigrationBlocker{Kind: kind, ID: id})
}

func (j *migrationJob) mapTasks() {
	primary := j.plan.Source.ID
	controllers := j.report.Source[primary+"/controller"]
	authority := make(map[ports.TaskID]record.MigrationTask)
	add := func(source string, t record.MigrationTask) {
		if _, ok := authority[t.ID]; ok {
			j.block("task_id_conflict", string(t.ID))
			return
		}
		authority[t.ID] = t
		j.report.Mappings = append(j.report.Mappings, ControlMigrationMapping{Source: source, Old: t.ID, Task: t.ID, Owner: t.Owner, Parent: t.Parent})
	}
	for _, t := range controllers.Tasks {
		add(primary, t)
	}
	if j.plan.Source.Kind == "desktop" {
		j.mapDesktop(primary, add, authority)
	}
	nodes := slices.Clone(j.plan.Nodes)
	if j.plan.Source.Kind == "sqlite" && j.plan.Source.Home != "" {
		nodes = append(nodes, ControlMigrationNode{ID: primary, Home: j.plan.Source.Home})
	}
	seen := make(map[ports.NodeBinding]bool)
	for _, id := range controllers.Runs {
		if t, ok := authority[id]; !ok || t.Node.Instance == "" {
			j.block("unbound_authoritative_run", string(id))
		}
	}
	for _, node := range nodes {
		binding := j.report.Source[node.ID+"/node"].Binding
		embedded := j.report.Source[node.ID+"/tasks"].Binding.Instance
		if binding.Instance == "" || binding.Node == "" || binding.Cluster != controllers.Binding.Cluster ||
			seen[binding] || embedded != "" && embedded != binding.Instance {
			j.block("node_binding_conflict", node.ID)
			continue
		}
		seen[binding] = true
		j.mapReplicas(node.ID, binding, authority, controllers.Runs)
	}
	for _, binding := range controllers.Nodes {
		if !seen[binding] {
			j.block("missing_node_ledger", string(binding.Node))
		}
	}
	for _, t := range authority {
		if t.Node.Instance != "" && !seen[t.Node] {
			j.block("missing_task_node_binding", string(t.ID)+":"+string(t.Node.Node))
		}
	}
	links := make(map[string]map[ports.TaskID]ports.TaskID)
	for _, mapping := range j.report.Mappings {
		if links[mapping.Source] == nil {
			links[mapping.Source] = make(map[ports.TaskID]ports.TaskID)
		}
		if prior := links[mapping.Source][mapping.Old]; prior != "" && prior != mapping.Task {
			j.block("historical_address_conflict", mapping.Source+":"+string(mapping.Old))
		}
		links[mapping.Source][mapping.Old] = mapping.Task
	}
}

func (j *migrationJob) mapDesktop(id string, add func(string, record.MigrationTask), authority map[ports.TaskID]record.MigrationTask) {
	if j.report.Source[id+"/node"].Binding.Instance != "" || j.report.Source[id+"/tasks"].Binding.Instance != "" {
		j.block("desktop_is_execution_replica", id)
	}
	workflows := j.report.Source[id+"/workflows"]
	for _, t := range workflows.Tasks {
		if t.Mirror {
			j.block("orphan_workflow_replica", string(t.ID))
			continue
		}
		add(id, t)
	}
	ledger := j.report.Source[id+"/tasks"]
	execution := make(map[ports.TaskID]record.MigrationTask, len(ledger.Tasks))
	for _, t := range ledger.Tasks {
		execution[t.ID] = t
		switch {
		case t.Mirror:
			j.block("orphan_task_replica", string(t.ID))
		case t.Kind == ports.ChildTask || t.Kind == ports.FinalTask:
			if member, ok := authority[t.ID]; !ok || !migrationMemberMatches(t, member) {
				j.block("unbound_workflow_member", string(t.ID))
			}
		default:
			add(id, t)
		}
	}
	for _, t := range workflows.Tasks {
		if t.Parent != "" && t.Run != "" && (execution[t.ID].Run != t.Run || ledger.Runs[t.Run] != t.ID) {
			j.block("missing_workflow_member_execution", string(t.ID))
		}
	}
	for run, member := range workflows.Runs {
		if run != authority[member].Run && ledger.Runs[run] != member {
			j.block("missing_workflow_member_execution", string(member)+":"+string(run))
		}
	}
}

func migrationMemberMatches(local, expected record.MigrationTask) bool {
	return expected.Parent != "" && local.Kind == expected.Kind && local.Parent == expected.Parent && local.Member == expected.Member &&
		local.Run == expected.Run && local.Repo == expected.Repo && local.Base == expected.Base && local.Spec == expected.Spec &&
		ports.Equal(local.Generation, expected.Generation) &&
		local.Manifest != "" && local.Manifest == expected.Manifest
}

func (j *migrationJob) mapReplicas(source string, binding ports.NodeBinding, authority map[ports.TaskID]record.MigrationTask, runs map[ports.RunID]ports.TaskID) {
	byLocal := make(map[ports.TaskID][]record.MigrationTask)
	for _, t := range authority {
		if t.Node != binding {
			continue
		}
		local := t.Local
		if local == "" {
			local = t.ID
		}
		byLocal[local] = append(byLocal[local], t)
	}
	ledger := j.report.Source[source+"/tasks"]
	for _, t := range ledger.Tasks {
		candidates := byLocal[t.ID]
		if len(candidates) != 1 {
			kind := "unbound_node_task"
			if _, exists := authority[t.ID]; exists {
				kind = "task_id_conflict"
			}
			j.block(kind, string(t.ID))
			continue
		}
		owner := candidates[0]
		if owner.Parent == "" {
			origin := t.Mirror || t.Origin == "api"
			if owner.Migrated {
				origin = t.Migrated && t.Owner == owner.Owner
			}
			if t.Kind != ports.StandaloneTask || !origin || t.Spec != owner.Spec || t.Base != owner.Base || t.Repo != owner.Repo || t.Run != owner.Run {
				j.block("node_task_binding_conflict", string(t.ID))
				continue
			}
		} else if !migrationMemberMatches(t, owner) {
			j.block("node_member_binding_conflict", string(t.ID))
			continue
		}
		if source != j.plan.Source.ID || t.ID != owner.ID {
			j.report.Mappings = append(j.report.Mappings, ControlMigrationMapping{Source: source, Old: t.ID,
				Task: owner.ID, Owner: owner.Owner, Parent: owner.Parent, Replica: true})
		}
	}
	for _, owner := range authority {
		if owner.Node != binding || owner.Run == "" {
			continue
		}
		local := owner.Local
		if local == "" {
			local = owner.ID
		}
		if ledger.Runs[owner.Run] != local {
			j.block("missing_node_execution", source+":"+string(owner.ID)+":"+string(owner.Run))
		}
	}
	for run, id := range runs {
		owner := authority[id]
		if owner.Node != binding || run == owner.Run {
			continue
		}
		local := owner.Local
		if local == "" {
			local = owner.ID
		}
		if ledger.Runs[run] != local {
			j.block("missing_node_execution", source+":"+string(id)+":"+string(run))
		}
	}
	for _, t := range j.report.Source[source+"/workflows"].Tasks {
		if t.Kind != ports.ParentTask {
			continue
		}
		owner := authority[t.ID]
		site := owner.Sites[binding.Node]
		if !t.Mirror || t.Node != binding || owner.Kind != ports.ParentTask ||
			t.Base != owner.Base || t.Graph != owner.Graph || t.Repo != site.Repo || site.Instance != binding.Instance {
			j.block("node_workflow_binding_conflict", string(t.ID))
			continue
		}
		if source != j.plan.Source.ID {
			j.report.Mappings = append(j.report.Mappings, ControlMigrationMapping{Source: source, Old: t.ID, Task: t.ID, Owner: authority[t.ID].Owner, Replica: true})
		}
	}
}

func (j *migrationJob) links() map[string]map[ports.TaskID]ports.TaskID {
	result := map[string]map[ports.TaskID]ports.TaskID{j.plan.Source.ID: {}}
	for _, n := range j.plan.Nodes {
		result[n.ID] = make(map[ports.TaskID]ports.TaskID)
	}
	for _, m := range j.report.Mappings {
		if result[m.Source] == nil {
			result[m.Source] = make(map[ports.TaskID]ports.TaskID)
		}
		result[m.Source][m.Old] = m.Task
	}
	return result
}

func (j *migrationJob) readManifest() (saved ControlMigrationReport, err error) {
	dir := j.plan.Target.Directory
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return saved, migrationError(ports.ErrBindingChanged, "The migration target must be the original private candidate directory.")
	}
	raw, err := platform.ReadRegularFile(filepath.Join(dir, controlMigrationManifest), 64<<20)
	if err != nil {
		return saved, migrationError(ports.ErrNotFound, "The target has no readable migration manifest.")
	}
	if err = json.Unmarshal(raw, &saved); err != nil || saved.Version != 1 || saved.PlanSHA256 != j.report.PlanSHA256 ||
		saved.Kind != j.report.Kind || saved.Database != j.report.Database || saved.DatabaseSHA != j.report.DatabaseSHA {
		return saved, migrationError(ports.ErrBindingChanged, "The target manifest belongs to a different migration plan or database.")
	}
	if saved.SourceSHA256 != j.report.SourceSHA256 {
		return saved, migrationError(ports.ErrStaleRequest, "The source changed after copying. Preserve both databases and reconcile before switching.")
	}
	return saved, nil
}

func (j *migrationJob) sourceFile(key string) string {
	for _, f := range j.files {
		if f.key == key {
			return f.copy
		}
	}
	return ""
}

func assertCopiedTables(source, target record.MigrationLedger) error {
	for name, table := range source.Tables {
		if target.Tables[name] != table {
			return migrationError(ports.ErrStateCorrupt, "Copied data differs in table "+name+".")
		}
	}
	return nil
}

func migrationDigests(ledgers map[string]record.MigrationLedger) map[string]ports.SHA256 {
	result := make(map[string]ports.SHA256, len(ledgers))
	for name, l := range ledgers {
		result[name] = l.Digest
	}
	return result
}

func (j *migrationJob) verifyTarget(ctx context.Context, tmp string, saved ControlMigrationReport) (ControlMigrationReport, error) {
	if saved.State != "ready" {
		return saved, migrationError(ports.ErrBusy, "The target has an unfinished migration. Repeat migrate with the same inspected digest.")
	}
	if j.plan.Source.Home != "" {
		l := layoutForHome(filepath.Join(j.plan.Target.Directory, "data"))
		resolved, err := migrationExecutionLayout(l)
		if err != nil || resolved.executionRoot != j.execution || saved.ExecutionSHA != j.report.ExecutionSHA {
			return saved, migrationError(ports.ErrBindingChanged, "The candidate execution directory binding is missing or changed.")
		}
		settings, err := migrationSettings(l)
		if err != nil || settingsDigest(settings) != j.report.SettingsSHA || saved.SettingsSHA != j.report.SettingsSHA {
			return saved, migrationError(ports.ErrBindingChanged, "The candidate host settings are missing, invalid or changed.")
		}
	}
	if saved.Archive != "" {
		got, err := migrationFileDigest(ctx, filepath.Join(j.plan.Target.Directory, "controller.dump"), nil)
		if err != nil || got != saved.Archive {
			return saved, migrationError(ports.ErrStateCorrupt, "The PostgreSQL archive differs from the migration manifest.")
		}
	}
	target, err := j.inspectTarget(ctx, tmp, j.plan.Target.Directory)
	if err != nil {
		return saved, err
	}
	if !maps.Equal(migrationDigests(saved.Target), migrationDigests(target)) {
		return saved, migrationError(ports.ErrStaleRequest, "The target changed after migration. Preserve both databases. Rollback requires reconciliation of the new writes.")
	}
	if err := checkMigrationTargetIdle(target); err != nil {
		return saved, err
	}
	saved.State = "verified"
	return saved, nil
}

func (j *migrationJob) inspectTarget(ctx context.Context, tmp, root string) (map[string]record.MigrationLedger, error) {
	target := make(map[string]record.MigrationLedger)
	s := j.plan.Source
	type payload struct{ key, role, path string }
	var files []payload
	if s.Kind == "desktop" || s.Home != "" {
		l := layoutForHome(filepath.Join(root, "data"))
		files = []payload{{"tasks", "tasks", l.TasksDB}, {"workflows", "workflows", sqlite.ParentPath(l.TasksDB)},
			{"requests", "requests", l.RequestsDB}, {"projects", "projects", sqlite.ProjectPath(l.TasksDB)},
			{"node", "node", l.NodeJournalDB}, {"controller", "controller", l.controllerPath()}}
	} else if s.Kind == "sqlite" {
		files = []payload{{"controller", "controller", filepath.Join(root, "controller.db")}}
	}
	for i, f := range files {
		copy := filepath.Join(tmp, fmt.Sprintf("target-%d.db", i))
		err := captureMigrationSQLite(ctx, f.path, copy)
		if errors.Is(err, os.ErrNotExist) && f.role == "projects" && j.sourceFile(s.ID+"/projects") == "" {
			continue
		}
		if err != nil {
			return nil, migrationError(ports.ErrStateCorrupt, "A required target ledger is missing or unreadable: "+f.key)
		}
		l, err := sqlite.InspectMigrationLedger(ctx, copy, f.role)
		if err != nil {
			return nil, migrationError(ports.ErrStateCorrupt, "A target ledger failed integrity validation: "+f.key)
		}
		target[f.key] = l
	}
	if s.Kind == "postgres" {
		ledger, err := postgres.InspectControlMigration(ctx, j.targetPG)
		if err != nil {
			return nil, err
		}
		target["controller"] = ledger
	}
	return target, nil
}
