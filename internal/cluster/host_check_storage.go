package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type checkUpload struct {
	Bytes  int64
	Digest ports.SHA256
	Chunk  *ports.BundleChunk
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

func (s *NodeHostChecks) receive(ctx context.Context, node ports.NodeBinding, key hostCheckKey, u *checkUpload) error {
	if key.Site != node || u == nil || u.Chunk == nil || u.Bytes <= 0 || u.Bytes > maxRPCBytes || !contract.ValidSHA(u.Digest) {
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
	_, err = receiveBundleChunk(path+".upload", u.Bytes, *u.Chunk)
	return err
}

func (s *NodeHostChecks) uploaded(ctx context.Context, node ports.NodeBinding, key hostCheckKey, u *checkUpload) (*checkTransfer, error) {
	if key.Site != node || u == nil || u.Chunk != nil || u.Bytes <= 0 || u.Bytes > maxRPCBytes || !contract.ValidSHA(u.Digest) {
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
	var t checkTransfer
	if err := decodeStrict(raw, &t); err != nil || t.Key != key {
		return nil, invalidBundle()
	}
	if err := os.Remove(path + ".upload"); err != nil {
		return nil, err
	}
	return &t, nil
}

// The reservation survives listener and scheduler restarts. Only its owner
// can issue a process for this lease key.
func (s *NodeHostChecks) reserve(key hostCheckKey, hash ports.SHA256) error {
	path, err := s.checkPath(key)
	if err != nil {
		return err
	}
	if err := os.Mkdir(path, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			known, readErr := readCheckFile(filepath.Join(path, "claim"), 128)
			if readErr == nil && string(known) == string(hash) {
				return contract.Error(ports.ErrExecutionUnknown, &key.Task)
			}
			return contract.Error(ports.ErrRequestConflict, &key.Task)
		}
		return err
	}
	if err := atomicFile(filepath.Join(path, "claim"), []byte(hash)); err != nil {
		return err
	}
	root, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(root.Sync(), root.Close())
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
	raw, err := readCheckFile(filepath.Join(path, "result"), maxRPCBytes)
	if errors.Is(err, os.ErrNotExist) {
		// The gate could have been opened before the node exited. Reap any
		// retained PID-birth identity; never issue another command on this lease.
		if raw, e := readCheckFile(filepath.Join(path, "process"), 4096); e == nil && s.Inspector != nil {
			var group ports.ProcessGroup
			if json.Unmarshal(raw, &group) != nil || group.PGID != group.Leader.PID || group.Leader.PID <= 0 || group.Leader.Birth == "" {
				return out, contract.Error(ports.ErrInvalidEvidence, &key.Task)
			}
			if _, err := s.Inspector.StopOwnedGroup(ctx, group, 2*time.Second); err != nil {
				return out, err
			}
		}
		return out, contract.Error(ports.ErrExecutionUnknown, &key.Task)
	}
	if err != nil {
		return out, err
	}
	var result savedCheckResult
	if err := decodeStrict(raw, &result); err != nil {
		return out, err
	}
	if result.Code != "" {
		return out, contract.Error(result.Code, &key.Task)
	}
	return hostCheckResponse{State: ports.HostHandoffClaimed, Key: key, Report: result.Report}, nil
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
			return atomicFile(filepath.Join(path, "process"), data)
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
