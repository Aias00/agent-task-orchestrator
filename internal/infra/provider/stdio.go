package provider

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type streamReader struct {
	ctx  context.Context
	read func(context.Context, []byte) (int, error)
}

func (r streamReader) Read(data []byte) (int, error) { return r.read(r.ctx, data) }

type protocolFrame struct {
	data []byte
	err  error
}

var errUnterminatedFrame = errors.New("provider protocol frame is missing its newline")

func splitProtocolFrame(data []byte, eof bool) (int, []byte, error) {
	if !eof || len(data) == 0 || bytes.ContainsRune(data, '\n') {
		return bufio.ScanLines(data, eof)
	}
	return 0, nil, errUnterminatedFrame
}

type stdio struct {
	child      ports.ChildProcess
	frames     <-chan protocolFrame
	cancel     context.CancelFunc
	done       <-chan struct{}
	stderrDone <-chan struct{}
	limit      int
	writeLimit int
}

func openStdio(ctx context.Context, child ports.ChildProcess, limit int) *stdio {
	readCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	frames := make(chan protocolFrame, 1)
	done, stderrDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer close(frames)
		scanner := bufio.NewScanner(streamReader{readCtx, child.ReadStdout})
		scanner.Buffer(make([]byte, 16<<10), limit+2)
		scanner.Split(splitProtocolFrame)
		send := func(f protocolFrame) bool {
			select {
			case frames <- f:
				return true
			case <-readCtx.Done():
				return false
			}
		}
		for scanner.Scan() {
			if !send(protocolFrame{data: bytes.Clone(scanner.Bytes())}) {
				return
			}
		}
		err := io.EOF
		if scanErr := scanner.Err(); scanErr != nil {
			err = errors.Join(io.EOF, scanErr)
		}
		_ = send(protocolFrame{err: err})
	}()
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(io.Discard, streamReader{readCtx, child.ReadStderr})
	}()
	return &stdio{child: child, frames: frames, cancel: cancel, done: done, stderrDone: stderrDone, limit: limit}
}

func (s *stdio) write(ctx context.Context, value any) error {
	frame := jsonData(value)
	limit := s.writeLimit
	if limit == 0 {
		limit = s.limit
	}
	if len(frame) == 0 || len(frame) > limit {
		return &ports.APIError{Code: badProtocol, Message: "Provider protocol frame exceeds its size limit."}
	}
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return s.child.Write(writeCtx, append(frame, '\n'))
}

func (s *stdio) read(ctx context.Context, tick <-chan time.Time) (object, bool, error) {
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-tick:
		return nil, true, nil
	case frame, more := <-s.frames:
		row, err := s.decode(frame, more)
		return row, false, err
	}
}

func (s *stdio) decode(frame protocolFrame, more bool) (object, error) {
	if !more {
		return nil, io.EOF
	}
	if frame.err != nil {
		return nil, frame.err
	}
	if len(frame.data) > s.limit {
		return nil, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	if len(bytes.TrimSpace(frame.data)) == 0 {
		return nil, nil
	}
	return decode(frame.data)
}

// finish closes input, gives the bridge a bounded exit window, then cleans
// only the independently identified group. The run owner retains unknowns.
func (s *stdio) finish(ctx context.Context, inspector ports.ProcessInspector) error {
	defer func() {
		s.cancel()
		_ = platform.CloseStreams(s.child)
		<-s.done
		<-s.stderrDone
	}()
	_ = s.child.CloseInput()
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	grace, stop := context.WithTimeout(cleanup, 300*time.Millisecond)
	result, err := s.child.Reap(grace)
	stop()
	if err == nil && result.Cleanup == ports.ProcessExited {
		return nil
	}
	if inspector == nil {
		return contract.Error(ports.ErrCleanupBlocked, nil)
	}
	group := s.child.Group()
	members, memberErr := inspector.Members(cleanup, group.PGID)
	if memberErr == nil {
		group.Witnesses = members
	}
	disposition, err := inspector.StopOwnedGroup(cleanup, group, 300*time.Millisecond)
	if err != nil || disposition != ports.ProcessExited && disposition != ports.ProcessAbsent {
		return contract.Error(ports.ErrCleanupBlocked, nil)
	}
	result, err = s.child.Reap(cleanup)
	if err != nil || result.Cleanup != ports.ProcessExited {
		return contract.Error(ports.ErrCleanupBlocked, nil)
	}
	return nil
}
