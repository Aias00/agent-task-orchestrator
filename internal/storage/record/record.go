// Package record contains the persisted codecs used by both SQL authorities.
package record

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func Error(code ports.ErrorCode) error {
	return &ports.APIError{Code: code, Message: "Storage operation could not be completed."}
}

func Is(err error, code ports.ErrorCode) bool {
	var api *ports.APIError
	return errors.As(err, &api) && api.Code == code
}

func ID(kind string) (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", Error(ports.ErrInternal)
	}
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return kind + "-" + hex.EncodeToString(id[:]), nil
}

func Digest(b []byte) ports.SHA256 {
	sum := sha256.Sum256(b)
	return ports.SHA256(hex.EncodeToString(sum[:]))
}

func Time(seconds float64) time.Time {
	return time.Unix(0, int64(seconds*1e9)).UTC()
}

func StoredTime(seconds *float64) *time.Time {
	if seconds == nil || !(*seconds > 0 && *seconds < 1<<33) {
		return nil
	}
	return new(Time(*seconds))
}

func Unix(t time.Time) float64 {
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}

func Now() float64 { return Unix(time.Now()) }

func JSON(value any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return "", Error(ports.ErrInvalidJSON)
	}
	return string(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

func Decode[T any](value string) (T, error) {
	var decoded T
	if err := json.Unmarshal([]byte(value), &decoded); err != nil {
		return decoded, Error(ports.ErrStateCorrupt)
	}
	return decoded, nil
}

func Document(value string) ports.JSONDocument {
	return json.RawMessage(value)
}

func Equal[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func Value(v ports.JSONDocument) any {
	if len(v) == 0 {
		return nil
	}
	return string(v)
}

type publicationFenceKey struct{}

// WithClusterFence carries the PG binding only while its task row remains
// locked. Local execution-host storage checks it before writing a Git ref.
func WithClusterFence(ctx context.Context, lease ports.TaskLease, binding ports.RunBinding) context.Context {
	return context.WithValue(ctx, publicationFenceKey{}, struct {
		lease   ports.TaskLease
		binding ports.RunBinding
	}{lease, binding})
}

func ClusterFenceMatches(ctx context.Context, local ports.RunBinding) bool {
	_, ok := ClusterPublicationLease(ctx, local)
	return ok
}

func ClusterPublicationLease(ctx context.Context, local ports.RunBinding) (ports.TaskLease, bool) {
	value, ok := ctx.Value(publicationFenceKey{}).(struct {
		lease   ports.TaskLease
		binding ports.RunBinding
	})
	if !ok || value.binding.RunID != local.RunID || value.binding.Task.Node == nil || local.Task.Node == nil ||
		*local.Task.Node != *value.binding.Task.Node || value.lease.TaskID != value.binding.Task.ID {
		return ports.TaskLease{}, false
	}
	expected := value.binding.Task.LocalTaskID
	return value.lease, expected != nil && *expected == local.Task.ID
}
