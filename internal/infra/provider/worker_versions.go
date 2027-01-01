package provider

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"golang.org/x/sys/unix"
)

const maxWorkerState = 2 << 20

type WorkerVersions struct {
	Adapter        Adapter
	Config         WorkerReleaseConfig
	ObserveStorage func() *ports.WorkerDiagnosticFact
	Maintenance    func(context.Context) (ports.FileLease, error)
	cache          atomic.Pointer[ports.DoctorReport]
	refreshMu      sync.Mutex
}

type installedWorker struct {
	Version string       `json:"version"`
	SHA     ports.SHA256 `json:"sha256"`
}

type workerChange struct {
	ID      ports.SHA256               `json:"id"`
	Old     installedWorker            `json:"old"`
	Next    *installedWorker           `json:"next,omitempty"`
	Witness ports.SHA256               `json:"witness"`
	Receipt ports.WorkerVersionReceipt `json:"receipt"`
}

type workerReleaseState struct {
	Active   map[ports.ProviderKind]installedWorker      `json:"active"`
	Pending  *workerChange                               `json:"pending,omitempty"`
	Receipts map[ports.SHA256]ports.WorkerVersionReceipt `json:"receipts"`
}

func readWorkerState(root string) (workerReleaseState, error) {
	out := workerReleaseState{
		Active:   map[ports.ProviderKind]installedWorker{},
		Receipts: map[ports.SHA256]ports.WorkerVersionReceipt{},
	}
	if err := privateWorkerRoot(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return out, err
	}
	err := readReleaseJSON(filepath.Join(root, "state.json"), maxWorkerState, &out)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil || out.Active == nil || out.Receipts == nil {
		return out, os.ErrInvalid
	}
	return out, nil
}

func (s workerReleaseState) install(kind ports.ProviderKind, release installedWorker) {
	if release.SHA == "" {
		delete(s.Active, kind)
	} else {
		s.Active[kind] = release
	}
}

func workerReleasePath(root string, kind ports.ProviderKind, release installedWorker) string {
	if !contract.ManagedWorker(kind) || !contract.ValidSHA(release.SHA) || !contract.ExactWorkerVersion(release.Version) {
		return ""
	}
	return filepath.Join(root, string(kind)+"-"+string(release.SHA))
}

func activeWorkerExecutable(root string, kind ports.ProviderKind, verifyPending bool) string {
	state, err := readWorkerState(root)
	if err != nil {
		// Disable fallback on a damaged selection ledger. Falling back could
		// select a different version without an operator decision.
		return filepath.Join(root, "invalid-state")
	}
	release := state.Active[kind]
	if state.Pending != nil && state.Pending.Receipt.Provider == kind && !verifyPending {
		release = state.Pending.Old
	}
	if release.SHA == "" {
		return ""
	}
	dir := workerReleasePath(root, kind, release)
	if dir == "" {
		return filepath.Join(root, "invalid-state")
	}
	return filepath.Join(dir, workerReleaseEntrypoint(kind))
}

func (m *WorkerVersions) root() string { return m.Adapter.Config.WorkerReleaseRoot }

func (m *WorkerVersions) lock(ctx context.Context, exclusive bool) (ports.FileLease, error) {
	root := m.root()
	if !filepath.IsAbs(root) {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if privateWorkerRoot(root) != nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	lock, err := (platform.Locks{}).TryAcquire(ctx, filepath.Join(root, "maintenance.lock"), exclusive)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, contract.Error(ports.ErrBusy, nil)
	}
	if err != nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return lock, nil
}

func privateWorkerRoot(root string) error {
	if err := platform.EnsurePrivateDir(root, false); errors.Is(err, platform.ErrPrivateDir) {
		return os.ErrInvalid
	} else {
		return err
	}
}

func (m *WorkerVersions) write(state workerReleaseState) error {
	data, err := json.Marshal(state)
	if err != nil || len(data) > maxWorkerState {
		return os.ErrInvalid
	}
	return platform.WriteAtomicFile(filepath.Join(m.root(), "state.json"), data, true)
}

func (m *WorkerVersions) Cached() ports.DoctorReport {
	if report := m.cache.Load(); report != nil {
		return *report
	}
	return ports.DoctorReport{}
}

func (m *WorkerVersions) Refresh(ctx context.Context) (ports.DoctorReport, error) {
	if !m.refreshMu.TryLock() {
		return ports.DoctorReport{}, contract.Error(ports.ErrBusy, nil)
	}
	defer m.refreshMu.Unlock()
	lock, err := m.lock(ctx, false)
	if err != nil {
		// Inventory also supports an uninitialized or read-only ATO home.
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != ports.ErrUnsupportedCapability {
			return ports.DoctorReport{}, err
		}
	} else {
		defer lock.Release()
	}
	return m.refresh(ctx)
}

func (m *WorkerVersions) refresh(ctx context.Context) (ports.DoctorReport, error) {
	adapter := m.Adapter
	adapter.Config.measureRejectedWorkers = true
	adapter.Config.isolateWorkerProbe = true
	report, err := adapter.Diagnose(ctx, ports.DoctorRequest{ProbeVersions: true})
	if err != nil {
		return report, contract.Error(ports.ErrProviderProbeFailed, nil)
	}
	if m.ObserveStorage != nil {
		report.WorktreeStorage = m.ObserveStorage()
	}
	m.annotateReleases(report.WorkerDiagnostics)
	m.cache.Store(&report)
	return report, nil
}

func (m *WorkerVersions) annotateReleases(rows []ports.WorkerDiagnostic) {
	releases, sourceErr := readWorkerReleases(m.Config)
	secrets := m.Adapter.secrets()
	for i := range rows {
		row := &rows[i]
		switch {
		case !contract.ManagedWorker(row.Provider):
			row.Management = "unsupported"
		case row.Pinned && !slices.Contains(m.Config.AdoptPins, row.Provider):
			row.Management = "explicit_pin"
		case m.Config.Manifest == "":
			row.Management = "source_unconfigured"
		case sourceErr != nil:
			row.Management = "source_invalid"
		case !m.Config.AllowRemote:
			row.Management = "remote_disabled"
		default:
			row.Management = "available"
		}
		for _, release := range releases {
			if release.Provider == row.Provider && !containsSecret([]byte(release.Version), secrets) {
				row.AvailableVersions = append(row.AvailableVersions, release.Version)
			}
		}
		slices.Sort(row.AvailableVersions)
	}
}

// Publish the observed selection without running any probes in the heartbeat
// or replacing diagnostics for unrelated Workers.
func (m *WorkerVersions) publishWorker(kind ports.ProviderKind, measured ports.DoctorReport) {
	m.annotateReleases(measured.WorkerDiagnostics)
	report := m.Cached()
	report.WorkerDiagnostics = slices.DeleteFunc(slices.Clone(report.WorkerDiagnostics), func(d ports.WorkerDiagnostic) bool {
		return d.Provider == kind
	})
	report.WorkerDiagnostics = append(report.WorkerDiagnostics, measured.WorkerDiagnostics...)
	report.Diagnostics = slices.DeleteFunc(slices.Clone(report.Diagnostics), func(d ports.CapabilityDiagnostic) bool {
		return d.Declaration.Provider == kind && d.Declaration.Role == ports.ProcessWorker
	})
	report.Diagnostics = append(report.Diagnostics, measured.Diagnostics...)
	m.cache.Store(&report)
}

func (m *WorkerVersions) Status(q ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error) {
	if err := contract.ValidateWorkerVersionRequest(ports.OpWorkerVersionStatus, q); err != nil {
		return ports.WorkerVersionReceipt{}, err
	}
	state, err := readWorkerState(m.root())
	if err != nil {
		return ports.WorkerVersionReceipt{}, contract.Error(ports.ErrStateCorrupt, nil)
	}
	id := workerChangeID(q)
	if state.Pending != nil && state.Pending.ID == id {
		r := state.Pending.Receipt
		r.Result = "pending"
		return r, nil
	}
	if r, exists := state.Receipts[id]; exists {
		return r, nil
	}
	return ports.WorkerVersionReceipt{}, contract.Error(ports.ErrNotFound, nil)
}

func (m *WorkerVersions) target(q ports.WorkerVersionRequest) (workerRelease, string) {
	if containsSecret([]byte(q.Version), m.Adapter.secrets()) {
		return workerRelease{}, "version_unavailable"
	}
	if _, pin := m.Adapter.executableOverride(q.Provider); pin != "" && !slices.Contains(m.Config.AdoptPins, q.Provider) {
		return workerRelease{}, "explicit_pin"
	}
	if m.Config.Manifest == "" {
		return workerRelease{}, "source_unconfigured"
	}
	releases, err := readWorkerReleases(m.Config)
	if err != nil {
		return workerRelease{}, "source_invalid"
	}
	for _, r := range releases {
		if r.Provider == q.Provider && r.Version == q.Version {
			return r, ""
		}
	}
	return workerRelease{}, "version_unavailable"
}

func (m *WorkerVersions) Preview(ctx context.Context, node ports.NodeBinding, q ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error) {
	if err := contract.ValidateWorkerVersionRequest(ports.OpWorkerVersionPreview, q); err != nil {
		return ports.WorkerVersionReceipt{}, err
	}
	r := m.receipt(node, q)
	if r.Target == "" {
		return r, contract.Error(ports.ErrUsage, nil)
	}
	_, r.Stage = m.target(q)
	r.Result = "preview"
	if r.Stage != "" {
		r.Result = "rejected"
	}
	r.Before = measureWorker(ctx, m.Adapter, q.Provider, "").version
	return r, nil
}

func (m *WorkerVersions) receipt(node ports.NodeBinding, q ports.WorkerVersionRequest) ports.WorkerVersionReceipt {
	target := q.Version
	if containsSecret([]byte(target), m.Adapter.secrets()) {
		target = ""
	}
	return ports.WorkerVersionReceipt{Node: node, Provider: q.Provider, Target: target, At: time.Now().UTC()}
}

func workerChangeID(q ports.WorkerVersionRequest) ports.SHA256 {
	return contract.SHA256([]byte(string(q.Owner) + "\x00" + string(q.Key)))
}

type workerMeasurement struct {
	witness ports.SHA256
	version string
	stage   string
	report  ports.DoctorReport
}

// measureWorker uses the same selection, protocol and host sandbox diagnosis
// as the Worker. The recovery witness is a digest of selection evidence.
func measureWorker(ctx context.Context, a Adapter, kind ports.ProviderKind, target string) workerMeasurement {
	var selected []ports.CapabilityDeclaration
	for _, d := range declarations {
		if d.Provider == kind && d.Role == ports.ProcessWorker {
			selected = append(selected, d)
		}
	}
	a.Config.measureRejectedWorkers = true
	a.Config.isolateWorkerProbe = true
	report, err := a.diagnose(ctx, ports.DoctorRequest{ProbeVersions: true}, selected, true, nil)
	if err != nil {
		return workerMeasurement{stage: "probe"}
	}
	version, stage := "", ""
	if len(report.WorkerDiagnostics) > 0 {
		version = report.WorkerDiagnostics[0].MeasuredVersion
	}
	for _, row := range report.WorkerDiagnostics {
		if row.MeasuredVersion != version {
			version = ""
		}
		if row.Preflight.State != ports.WorkerPassed && stage == "" {
			stage = "protocol"
		}
	}
	if stage == "" && (version == "" || target != "" && version != target) {
		stage = "version"
		for _, row := range report.WorkerDiagnostics {
			switch row.VersionProbe {
			case "login_required", "keychain_locked", "quota_limited":
				stage = row.VersionProbe
			}
		}
	}
	if stage == "" {
		for _, d := range report.Diagnostics {
			if d.Declaration.Name == "worker" && d.Available != nil && !*d.Available {
				stage = "sandbox"
			}
		}
	}
	// A nil availability on Codex batch means its native sandbox flags were
	// checked by preflight. No authenticated work is submitted by maintenance.
	witness := make([]any, 0, len(report.Diagnostics))
	for _, d := range report.Diagnostics {
		witness = append(witness, []any{d.Declaration, d.Installed, d.Available, d.Reason, d.Version, d.Path})
	}
	raw, _ := json.Marshal(witness)
	return workerMeasurement{witness: contract.SHA256(raw), version: version, stage: stage, report: report}
}

func (m *WorkerVersions) Recover(ctx context.Context) error {
	state, err := readWorkerState(m.root())
	if err != nil || state.Pending == nil {
		if err != nil {
			return contract.Error(ports.ErrStateCorrupt, nil)
		}
		return nil
	}
	lock, err := m.lock(ctx, true)
	if err != nil {
		return err
	}
	defer lock.Release()
	state, err = readWorkerState(m.root())
	if err != nil {
		return contract.Error(ports.ErrStateCorrupt, nil)
	}
	if state.Pending == nil {
		return nil
	}
	out, err := m.rollback(ctx, state, "interrupted")
	if out.Stage == "rollback_record" {
		return contract.Error(ports.ErrStateCorrupt, nil)
	}
	return err
}

func (m *WorkerVersions) rollback(ctx context.Context, state workerReleaseState, stage string) (ports.WorkerVersionReceipt, error) {
	change := state.Pending
	out := change.Receipt
	out.Result, out.Stage, out.Rollback = "failed", stage, "failed"
	// A repair may have replaced the active directory in place. Restore
	// its contents before reselecting or probing the previous release.
	if err := m.restoreRelease(change); err != nil {
		out.Stage = "rollback_record"
		return out, nil
	}
	// Persist the restored selection before probing. Keep the pending
	// receipt until the recovery result is durable.
	state.install(out.Provider, change.Old)
	if err := m.write(state); err != nil {
		out.Stage = "rollback_record"
		return out, nil
	}
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 40*time.Second)
	defer cancel()
	measured := measureWorker(check, m.Adapter, out.Provider, "")
	out.After = measured.version
	if measured.witness != "" && measured.witness == change.Witness {
		out.Rollback = "verified"
	}
	state.Pending = nil
	state.Receipts[change.ID] = out
	if err := m.write(state); err != nil {
		out.Stage, out.Rollback = "rollback_record", "failed"
	}
	if measured.witness != "" {
		m.publishWorker(out.Provider, measured.report)
	}
	return out, nil
}

func (m *WorkerVersions) Upgrade(ctx context.Context, node ports.NodeBinding, q ports.WorkerVersionRequest) (ports.WorkerVersionReceipt, error) {
	if err := contract.ValidateWorkerVersionRequest(ports.OpWorkerVersionUpgrade, q); err != nil {
		return ports.WorkerVersionReceipt{}, err
	}
	r := m.receipt(node, q)
	if r.Target == "" {
		return r, contract.Error(ports.ErrUsage, nil)
	}
	lock, err := m.lock(ctx, true)
	if err != nil {
		return r, err
	}
	defer lock.Release()
	state, err := readWorkerState(m.root())
	if err != nil {
		return r, contract.Error(ports.ErrStateCorrupt, nil)
	}
	if state.Pending != nil {
		recovered, err := m.rollback(ctx, state, "interrupted")
		if err != nil {
			return r, err
		}
		if recovered.Stage == "rollback_record" {
			return r, contract.Error(ports.ErrStateCorrupt, nil)
		}
		state, err = readWorkerState(m.root())
		if err != nil || state.Pending != nil {
			return r, contract.Error(ports.ErrStateCorrupt, nil)
		}
	}
	id := workerChangeID(q)
	if previous, ok := state.Receipts[id]; ok {
		if previous.Target != q.Version || previous.Provider != q.Provider || previous.Node != node {
			return r, contract.Error(ports.ErrRequestConflict, nil)
		}
		return previous, nil
	}
	if m.Maintenance == nil {
		return r, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if len(state.Receipts) >= 1024 {
		return r, contract.Error(ports.ErrBusy, nil)
	}
	admission, err := m.Maintenance(ctx)
	if err != nil {
		return r, err
	}
	defer admission.Release()
	record := func(result, stage string) (ports.WorkerVersionReceipt, error) {
		r.Result, r.Stage = result, stage
		state.Receipts[id] = r
		if err := m.write(state); err != nil {
			return r, contract.Error(ports.ErrStateCorrupt, nil)
		}
		return r, nil
	}
	release, reason := m.target(q)
	if reason != "" {
		return record("rejected", reason)
	}
	before := measureWorker(ctx, m.Adapter, q.Provider, "")
	r.Before, r.After = before.version, before.version
	if before.witness == "" || ctx.Err() != nil {
		return record("failed", "probe")
	}
	next := installedWorker{Version: release.Version, SHA: release.SHA}
	dir := workerReleasePath(m.root(), q.Provider, next)
	if state.Active[q.Provider] == next && before.version == q.Version && before.stage == "" &&
		m.verifyPackageSandbox(ctx, q.Provider, dir, q.Version) == "" {
		m.publishWorker(q.Provider, before.report)
		return record("already_current", "")
	}
	backup := m.releaseBackup(id)
	if _, err := os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
		return record("failed", "staging")
	}
	state.Pending = &workerChange{ID: id, Old: state.Active[q.Provider], Next: &next, Witness: before.witness, Receipt: r}
	if err := m.write(state); err != nil {
		return r, contract.Error(ports.ErrStateCorrupt, nil)
	}
	if stage := m.stage(ctx, release, dir, backup); stage != "" {
		if stage == "staging" {
			return m.rollback(ctx, state, stage)
		}
		state.Pending = nil
		return record("failed", stage)
	}
	state.install(q.Provider, next)
	if err := m.write(state); err != nil {
		return m.rollback(ctx, state, "commit")
	}
	adapter := m.Adapter
	adapter.Config.verifyPendingWorker = true
	after := measureWorker(ctx, adapter, q.Provider, q.Version)
	stage := after.stage
	if stage == "" {
		stage = m.verifyPackageSandbox(ctx, q.Provider, dir, q.Version)
	}
	if stage != "" || ctx.Err() != nil {
		if stage == "" {
			stage = "cancelled"
		}
		return m.rollback(ctx, state, "post_switch_"+stage)
	}
	pending := state.Pending
	state.Pending, r.After = nil, after.version
	out, err := record("upgraded", "")
	if err != nil {
		state.Pending = pending
		return m.rollback(ctx, state, "commit")
	}
	// The selection and successful receipt are now durable.
	_ = os.RemoveAll(backup)
	m.publishWorker(q.Provider, after.report)
	return out, nil
}

func (m *WorkerVersions) releaseBackup(id ports.SHA256) string {
	return filepath.Join(m.root(), ".previous-"+string(id))
}

func (m *WorkerVersions) restoreRelease(change *workerChange) error {
	if change.Next == nil { // Pending changes written before directory replacement.
		return nil
	}
	dir := workerReleasePath(m.root(), change.Receipt.Provider, *change.Next)
	if dir == "" || !contract.ValidSHA(change.ID) {
		return os.ErrInvalid
	}
	backup := m.releaseBackup(change.ID)
	if _, err := os.Lstat(backup); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Rename(backup, dir); err != nil {
		return err
	}
	return syncWorkerDirectory(m.root())
}

func (m *WorkerVersions) stage(ctx context.Context, release workerRelease, dir, backup string) string {
	tmp, err := os.MkdirTemp(m.root(), ".stage-")
	if err != nil {
		return "staging"
	}
	defer os.RemoveAll(tmp)
	archive, err := os.Create(filepath.Join(tmp, "release.tar.gz"))
	if err != nil {
		return "staging"
	}
	defer archive.Close()
	if stage := fetchWorkerRelease(ctx, m.Config, release, archive); stage != "" {
		return stage
	}
	candidate := filepath.Join(tmp, "package")
	if os.Mkdir(candidate, 0700) != nil || extractWorkerRelease(ctx, archive, candidate) != nil {
		return "unpack"
	}
	adapter := m.Adapter
	adapter.Config.WorkerReleaseRoot = ""
	adapter.Config.Executables = map[ports.ProviderKind]string{release.Provider: filepath.Join(candidate, workerReleaseEntrypoint(release.Provider))}
	if stage := measureWorker(ctx, adapter, release.Provider, release.Version).stage; stage != "" {
		return "candidate_" + stage
	}
	if stage := m.verifyPackageSandbox(ctx, release.Provider, candidate, release.Version); stage != "" {
		return "candidate_" + stage
	}
	return m.installWorkerRelease(candidate, dir, backup)
}

// Keep the old entry at a path that Recover can derive from the pending change.
func (m *WorkerVersions) installWorkerRelease(candidate, dir, backup string) string {
	if _, err := os.Lstat(dir); err == nil {
		if os.Rename(dir, backup) != nil || syncWorkerDirectory(m.root()) != nil {
			return "staging"
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "staging"
	}
	if os.Rename(candidate, dir) != nil || syncWorkerDirectory(m.root()) != nil {
		return "staging"
	}
	return ""
}

func (m *WorkerVersions) RemoteEnabled() bool { return m.Config.AllowRemote }
