package sqlite

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

const timelineKeySize = 32
const timelineKeySuffix = ".timeline-key"
const timelineCursorKeySuffix = ".timeline-cursor-key"
const timelineCursorDomain = "ato.run-timeline.v1"

type timelineCursor struct {
	Scope      ports.SHA256
	Source     ports.InstanceID
	Run        *ports.RunID
	After      ports.EventID
	High       ports.EventID
	Anchor     ports.SHA256
	Checkpoint bool
	Expires    int64
	ObservedAt float64
	Lifecycle  *timelineLifecycle
	// The digest binds even the largest whitelist within the cursor size limit.
	EventKinds ports.SHA256 `json:"event_kinds,omitempty"`
}

func (c timelineCursor) seal(aead cipher.AEAD) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, raw, []byte(timelineCursorDomain))), nil
}

func decodeTimelineCursor(aead cipher.AEAD, token string) (timelineCursor, error) {
	var cursor timelineCursor
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || base64.RawURLEncoding.EncodeToString(raw) != token {
		return cursor, contract.Error(ports.ErrUsage, nil)
	}
	data, err := aead.Open(nil, nil, raw, []byte(timelineCursorDomain))
	if err != nil || json.Unmarshal(data, &cursor) != nil {
		return cursor, contract.Error(ports.ErrUsage, nil)
	}
	return cursor, nil
}

func (s *Local) timelineSource(binding *ports.NodeBinding, key []byte) (ports.InstanceID, bool) {
	info, err := os.Stat(s.path)
	if err != nil || s.timelineFile == nil || !os.SameFile(s.timelineFile, info) {
		return "", false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	// Keep both the filesystem identity and private key out of the public DTO.
	digest, _ := json.Marshal([]any{timelineCursorDomain, key, stat.Dev, stat.Ino, s.instance, binding})
	return ports.InstanceID(contract.SHA256(digest)), true
}

func (s *Local) MatchesTimelineSource(node *ports.NodeBinding, expected ports.InstanceID) bool {
	key, err := s.timelineKey(false)
	if err != nil {
		return false
	}
	source, ok := s.timelineSource(node, key)
	return ok && source == expected
}

func readTimelineKey(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm() != 0o600 || stat.Size() != timelineKeySize {
		return nil, contract.Error(ports.ErrStateCorrupt, nil)
	}
	key := make([]byte, timelineKeySize)
	_, err = io.ReadFull(f, key)
	return key, err
}

func (s *Local) timelineKey(create bool) ([]byte, error) {
	path := s.path + timelineKeySuffix
	key, err := readTimelineKey(path)
	if !errors.Is(err, os.ErrNotExist) || !create {
		return key, err
	}
	return installTimelineKey(path, nil)
}

// EnsureTimelineKeys provisions the keys during writable host startup.
func (s *Local) EnsureTimelineKeys() error {
	if s.writer == nil {
		return contract.Error(ports.ErrForbidden, nil)
	}
	if _, err := s.timelineCursorKey(true, true); err != nil {
		return mapError(err)
	}
	_, err := s.timelineKey(true)
	return mapError(err)
}

// The cursor key survives a ledger restore. Reuse the original key on upgrade
// so that already issued version 1 cursors still authenticate.
func (s *Local) timelineCursorKey(initial, create bool) ([]byte, error) {
	path := s.path + timelineCursorKeySuffix
	key, err := readTimelineKey(path)
	if !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	key, err = readTimelineKey(s.path + timelineKeySuffix)
	if !create || err != nil && (!initial || !errors.Is(err, os.ErrNotExist)) {
		return key, err
	}
	return installTimelineKey(path, key)
}

func installTimelineKey(path string, key []byte) ([]byte, error) {
	// Publish only a complete key. Concurrent CLI processes converge on the
	// first installation, and none replace a key used by another reader.
	f, err := os.CreateTemp(filepath.Dir(path), ".timeline-key-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if key == nil {
		key = make([]byte, timelineKeySize)
		rand.Read(key)
	}
	_, err = f.Write(key)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if err = os.Link(f.Name(), path); errors.Is(err, os.ErrExist) {
		return readTimelineKey(path)
	}
	if err != nil {
		return nil, err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return key, dir.Sync()
}

func timelineCipher(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}
