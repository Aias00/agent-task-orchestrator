package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type checkUpload struct {
	Bytes        int64
	Digest       ports.SHA256
	TransferHash ports.SHA256
	Chunk        *ports.BundleChunk
}

func (s *NodeHostChecks) checkPath(key hostCheckKey) (string, error) {
	raw, err := json.Marshal(key)
	if err != nil {
		return "", err
	}
	root := filepath.Join(s.Root, "host-check-journal")
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	return filepath.Join(root, string(contract.SHA256(raw))), nil
}

func (s *NodeHostChecks) receive(ctx context.Context, node ports.NodeBinding, key hostCheckKey, u *checkUpload, authorize func() error) error {
	if key.Site != node || u == nil || u.Chunk == nil || u.Bytes <= 0 || u.Bytes > maxRPCBytes || !contract.ValidSHA(u.Digest) || !contract.ValidSHA(u.TransferHash) {
		return invalidBundle()
	}
	if err := validateBundleChunk(u.Bytes, *u.Chunk); err != nil {
		return err
	}
	path, err := s.checkPath(key)
	if err != nil {
		return err
	}
	lock, err := s.Locks.Acquire(ctx, path+".upload.lock", true)
	if err != nil {
		return err
	}
	defer lock.Release()
	if err := authorize(); err != nil {
		return err
	}
	_, err = receiveBundleChunk(path+".upload", u.Bytes, *u.Chunk)
	return err
}

func (s *NodeHostChecks) uploaded(ctx context.Context, node ports.NodeBinding, m checkTransferManifest, u *checkUpload) (*checkTransfer, error) {
	key := m.Key
	if key.Site != node || u == nil || u.Chunk != nil || u.Bytes <= 0 || u.Bytes > maxRPCBytes || !contract.ValidSHA(u.Digest) || !contract.ValidSHA(u.TransferHash) {
		return nil, invalidBundle()
	}
	path, err := s.checkPath(key)
	if err != nil {
		return nil, err
	}
	lock, err := s.Locks.Acquire(ctx, path+".upload.lock", true)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	raw, err := readCheckFile(path+".upload", u.Bytes)
	if err != nil || int64(len(raw)) != u.Bytes || contract.SHA256(raw) != u.Digest {
		return nil, invalidBundle()
	}
	t := checkTransfer{checkTransferManifest: m, Hash: u.TransferHash}
	if err := decodeStrict(raw, &t.Bytes); err != nil {
		return nil, invalidBundle()
	}
	if err := t.validate(node); err != nil {
		return nil, err
	}
	if err := os.Remove(path + ".upload"); err != nil {
		return nil, err
	}
	return &t, nil
}

// The reservation survives listener and scheduler restarts. Only its owner
// can issue a process for this lease key.
type checkReservation struct {
	Hash     ports.SHA256
	Manifest checkTransferManifest
}

func (s *NodeHostChecks) reserve(transfer checkTransfer) error {
	key := transfer.Key
	path, err := s.checkPath(key)
	if err != nil {
		return err
	}
	if err := os.Mkdir(path, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			known, readErr := s.readCheckReservation(key)
			if readErr == nil && known.Hash == transfer.Hash {
				return contract.Error(ports.ErrExecutionUnknown, &key.Task)
			}
			return contract.Error(ports.ErrRequestConflict, &key.Task)
		}
		return err
	}
	if s.afterReservationCreated != nil {
		s.afterReservationCreated(key)
	}
	raw, err := json.Marshal(checkReservation{Hash: transfer.Hash, Manifest: transfer.checkTransferManifest})
	if err != nil {
		return err
	}
	if err := atomicFile(filepath.Join(path, "claim"), raw); err != nil {
		return err
	}
	root, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(root.Sync(), root.Close())
}

func (s *NodeHostChecks) readCheckReservation(key hostCheckKey) (checkReservation, error) {
	var out checkReservation
	path, err := s.checkPath(key)
	if err != nil {
		return out, err
	}
	raw, err := readCheckFile(filepath.Join(path, "claim"), maxRPCBytes)
	if err != nil {
		return out, err
	}
	if contract.ValidSHA(ports.SHA256(raw)) {
		// An older listener retained only the hash.
		out.Hash = ports.SHA256(raw)
		return out, nil
	}
	err = decodeStrict(raw, &out)
	return out, err
}

func (s *NodeHostChecks) reservedManifest(key hostCheckKey) (*checkTransferManifest, error) {
	r, err := s.readCheckReservation(key)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, contract.Error(ports.ErrCleanupBlocked, &key.Task)
	}
	if r.Manifest.Key == (hostCheckKey{}) {
		return nil, nil
	}
	return &r.Manifest, nil
}

func validHostCheckRecovery(code ports.ErrorCode) bool {
	switch code {
	case ports.ErrStopped, ports.ErrExecutionUnknown, ports.ErrCleanupBlocked, ports.ErrUnsupportedCapability, ports.ErrInputPending:
		return true
	default:
		return false
	}
}

func (s *NodeHostChecks) checkRecovery(key hostCheckKey, save bool, code ports.ErrorCode) (ports.ErrorCode, error) {
	path, err := s.checkPath(key)
	if err != nil {
		return "", err
	}
	path += ".recovery"
	raw, err := readCheckFile(path, 128)
	if err == nil {
		existing := ports.ErrorCode(raw)
		if !validHostCheckRecovery(existing) {
			return "", contract.Error(ports.ErrInvalidEvidence, &key.Task)
		}
		return existing, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if !save {
		return "", nil
	}
	if err := atomicFile(path, []byte(code)); err != nil {
		return "", err
	}
	root, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return code, errors.Join(root.Sync(), root.Close())
}

func (s *NodeHostChecks) recoverStatus(ctx context.Context, status ports.StatusView) ports.StatusView {
	run := status.Run
	if run == nil || run.Reason == nil || *run.Reason != ports.ErrHostCheckHandoffPending {
		return status
	}
	h, err := s.Store.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: run.Binding.Task.ID})
	if err != nil || h.Open == nil || h.Open.RunID == nil || *h.Open.RunID != run.Binding.RunID || h.Plan == nil ||
		len(h.Leases) == 0 || h.State == ports.HostHandoffContinued || h.State == ports.HostHandoffInactive {
		return status
	}
	key := hostCheckKey{Task: h.Open.TaskID, Run: *h.Open.RunID, Open: h.Open.ID, Plan: h.PlanSHA,
		Source: h.Plan.Offer.Executor.Node, Site: h.Plan.Execute.Executor.Node, Lease: h.Leases[len(h.Leases)-1].Event.ID}
	recovery, err := s.checkRecovery(key, false, "")
	if err != nil || recovery == "" {
		return status
	}
	out, err := hostCheckRecoveryStatus(status, key, recovery)
	if err != nil {
		return status
	}
	return out
}

type savedCheckResult struct {
	Report *ports.HostCheckReport
	Code   ports.ErrorCode
}

func (s *NodeHostChecks) saveCheckResult(key hostCheckKey, report ports.HostCheckReport, runErr error) error {
	path, err := s.checkPath(key)
	if err != nil {
		return err
	}
	out := savedCheckResult{Report: &report}
	if runErr != nil {
		out = savedCheckResult{Code: errorCode(runErr)}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return atomicFile(filepath.Join(path, "result"), raw)
}

func (s *NodeHostChecks) restoreCheckResult(ctx context.Context, key hostCheckKey) (hostCheckResponse, error) {
	var out hostCheckResponse
	path, err := s.checkPath(key)
	if err != nil {
		return out, err
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, contract.Error(ports.ErrNotFound, &key.Task)
	}
	if err != nil || !info.IsDir() {
		return out, contract.Error(ports.ErrInvalidEvidence, &key.Task)
	}
	reservation, claimErr := s.readCheckReservation(key)
	raw, err := readCheckFile(filepath.Join(path, "result"), maxRPCBytes)
	var result savedCheckResult
	if err == nil && claimErr == nil && reservation.Manifest.Key == key && decodeStrict(raw, &result) == nil {
		if result.Report != nil && result.Code == "" {
			return hostCheckResponse{State: ports.HostHandoffClaimed, Key: key, Report: result.Report}, nil
		}
		if result.Report == nil && validHostCheckRecovery(result.Code) {
			return out, contract.Error(result.Code, &key.Task)
		}
	}
	// An incomplete or unreadable result leaves execution indeterminate.
	// Reap a retained identity without reissuing the command.
	if err := s.reapCheckProcess(ctx, key); err != nil {
		return out, err
	}
	return out, contract.Error(ports.ErrExecutionUnknown, &key.Task)
}

func (s *NodeHostChecks) reapCheckProcess(ctx context.Context, key hostCheckKey) error {
	path, err := s.checkPath(key)
	if err != nil {
		return err
	}
	raw, err := readCheckFile(filepath.Join(path, "process"), 4096)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	blocked := contract.Error(ports.ErrCleanupBlocked, &key.Task)
	var group ports.ProcessGroup
	if err != nil || s.Inspector == nil || decodeStrict(raw, &group) != nil ||
		group.PGID != group.Leader.PID || group.Leader.PID <= 0 || group.Leader.Birth == "" {
		return blocked
	}
	state, err := s.Inspector.StopOwnedGroup(ctx, group, 2*time.Second)
	if err != nil || state != ports.ProcessAbsent && state != ports.ProcessExited && state != ports.ProcessOther {
		return blocked
	}
	return nil
}

func (s *NodeHostChecks) jobHooks(key hostCheckKey, stop func(context.Context) (bool, error)) ports.ExecHooks {
	return ports.ExecHooks{
		Stop: stop,
		Started: func(group ports.ProcessGroup) error {
			if group.PGID != group.Leader.PID || group.Leader.PID <= 0 || group.Leader.Birth == "" {
				return contract.Error(ports.ErrInvalidEvidence, &key.Task)
			}
			path, err := s.checkPath(key)
			if err != nil {
				return err
			}
			data, err := json.Marshal(group)
			if err != nil {
				return err
			}
			if err := atomicFile(filepath.Join(path, "process"), data); err != nil {
				return err
			}
			dir, err := os.Open(path)
			if err != nil {
				return err
			}
			return errors.Join(dir.Sync(), dir.Close())
		},
		Reaped: func(_ context.Context, child ports.ProcessIdentity, _ bool) {
			path, err := s.checkPath(key)
			if err != nil {
				return
			}
			raw, err := readCheckFile(filepath.Join(path, "process"), 4096)
			var group ports.ProcessGroup
			if err == nil && decodeStrict(raw, &group) == nil && group.Leader == child {
				_ = os.Remove(filepath.Join(path, "process"))
			}
		},
	}
}

func readCheckFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, invalidBundle()
	}
	return io.ReadAll(io.LimitReader(f, limit+1))
}
