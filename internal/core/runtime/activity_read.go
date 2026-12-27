package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type activitySource struct {
	name string
	ts   time.Time
	size int64
	base ports.ActivityEvent
}

// The journal is append-only within a run. Historical batch adapters published
// complete stdout files at invocation exit, so their publication order is stable.
func activitySources(root *os.Root) []activitySource {
	source := func(name string) (activitySource, bool) {
		st, err := root.Lstat(name)
		if err != nil || !st.Mode().IsRegular() {
			return activitySource{}, false
		}
		return activitySource{name: name, ts: st.ModTime().UTC(), size: st.Size()}, true
	}
	if s, ok := source(activityLog); ok {
		return []activitySource{s}
	}
	var out []activitySource
	for _, pattern := range []string{"attempt-*/worker-*/stdout.jsonl", "attempt-*/review-*/format-*/review-*/stdout.log"} {
		names, _ := fs.Glob(root.FS(), pattern)
		for _, name := range names {
			s, ok := source(name)
			if !ok {
				continue
			}
			if _, err := fmt.Sscanf(name, "attempt-%d/", &s.base.Attempt); err != nil {
				continue
			}
			s.base.Actor, s.base.Stage, s.base.Step = "worker", "implement", "worker"
			if strings.Contains(name, "/review-") {
				s.base.Actor, s.base.Stage, s.base.Step = "reviewer", "review", "reviewer"
			}
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ts.Equal(out[j].ts) {
			return out[i].name < out[j].name
		}
		return out[i].ts.Before(out[j].ts)
	})
	return out
}

func (s activitySource) decode(raw []byte) []activityRow {
	if s.name == activityLog {
		var row activityRow
		if json.Unmarshal(raw, &row) != nil || row.Event.TS.IsZero() {
			return nil
		}
		row.Event.Command = activityText(row.Event.Command)
		row.Event.Path = activityText(row.Event.Path)
		row.Event.Summary = activityText(row.Event.Summary)
		row.Action = activityText(row.Action)
		return []activityRow{row}
	}
	var rows []activityRow
	parser := activityParser{base: s.base, emit: func(e ports.ActivityEvent) {
		rows = append(rows, activityRow{Event: e, Action: e.Summary})
	}}
	parser.line(raw, s.ts)
	return rows
}

// readActivityLine consumes even oversized lines without retaining their raw payload.
func readActivityLine(r *bufio.Reader) (raw []byte, n int, err error) {
	for {
		part, e := r.ReadSlice('\n')
		n += len(part)
		if n <= maxActivityLine {
			raw = append(raw, part...)
		} else {
			raw = nil
		}
		if e != bufio.ErrBufferFull {
			return raw, n, e
		}
	}
}

func (s activitySource) tail(root *os.Root) activityRow {
	f, err := root.Open(s.name)
	if err != nil {
		return activityRow{}
	}
	defer f.Close()
	size := int64(maxActivityLine)
	if s.name == activityLog {
		size = 8192
	}
	raw := make([]byte, min(s.size, size))
	_, _ = f.ReadAt(raw, s.size-int64(len(raw)))
	if s.name == activityLog {
		end := bytes.LastIndexByte(raw, '\n')
		if end < 0 {
			return activityRow{}
		}
		raw = raw[:end]
	} else {
		raw = bytes.TrimSuffix(raw, []byte{'\n'})
	}
	var latest activityRow
	for len(raw) > 0 {
		i := bytes.LastIndexByte(raw, '\n')
		rows := s.decode(raw[i+1:])
		var row activityRow
		if len(rows) > 0 {
			row = rows[len(rows)-1]
		}
		if latest.Event.TS.IsZero() {
			latest = row
		}
		if s.name == activityLog || row.Event.Kind != "heartbeat" && row.Event.Kind != "output" {
			latest.Action = row.Action
			break
		}
		if i < 0 {
			break
		}
		raw = raw[:i]
	}
	return latest
}

// ReadActivity reads only the selected run under the private runtime root.
// A line-end cursor keeps its original meaning. Inside a multi-event line the
// cursor identifies its starting offset and the number of events consumed.
func ReadActivity(ctx context.Context, root string, run ports.RunRecord, after string, limit int, page *ports.ActivityPage) error {
	id := run.Binding.Task.ID
	dir, err := runDirectory(root, id, run.Binding.RunID)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	trusted, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != filepath.Join(trusted, string(id), string(run.Binding.RunID)) {
		return invalid(ports.ErrInvalidEvidence)
	}
	files, err := os.OpenRoot(resolved)
	if err != nil {
		return err
	}
	defer files.Close()
	sources := activitySources(files)
	if len(sources) == 0 {
		return nil
	}
	last := sources[len(sources)-1].tail(files)
	if !last.Event.TS.IsZero() {
		page.Summary.CurrentAction = last.Action
		page.Summary.Stage, page.Summary.Step, page.Summary.Attempt = last.Event.Stage, last.Event.Step, last.Event.Attempt
		if page.Summary.LastEventAt == nil || last.Event.TS.After(*page.Summary.LastEventAt) {
			page.Summary.LastEventAt = &last.Event.TS
		}
	}
	if limit == 0 {
		return nil
	}
	var started int64
	if run.StartedAt != nil {
		started = run.StartedAt.UnixNano()
	}
	prefix := fmt.Sprintf("%019d-%s:", started, run.Binding.RunID)
	sourceIndex := 0
	skip := 0
	var offset int64
	if rest, ok := strings.CutPrefix(after, prefix); ok {
		source, position, _ := strings.Cut(rest, ":")
		line, index, partial := strings.Cut(position, ":")
		sourceIndex, err = strconv.Atoi(source)
		if err != nil || sourceIndex < 0 || sourceIndex >= len(sources) {
			return invalid(ports.ErrUsage)
		}
		offset, err = strconv.ParseInt(line, 10, 64)
		if err != nil || offset < 0 || offset > sources[sourceIndex].size {
			return invalid(ports.ErrUsage)
		}
		if partial {
			skip, err = strconv.Atoi(index)
			if err != nil || skip < 1 || offset == sources[sourceIndex].size {
				return invalid(ports.ErrUsage)
			}
		}
		page.NextCursor = after
	}
	trend, _ := json.Marshal(page.Summary.ReviewTrend)
	budget := len(trend)
	for i := sourceIndex; i < len(sources); i++ {
		s := sources[i]
		f, err := files.Open(s.name)
		if err != nil {
			return err
		}
		reader := bufio.NewReader(io.NewSectionReader(f, offset, s.size-offset))
		for offset < s.size {
			if err := ctx.Err(); err != nil {
				f.Close()
				return err
			}
			raw, n, err := readActivityLine(reader)
			if n == 0 || err != nil && (err != io.EOF || s.name == activityLog) {
				break
			}
			start := offset
			offset += int64(n)
			rows := s.decode(raw)
			if skip > 0 && skip >= len(rows) {
				f.Close()
				return invalid(ports.ErrUsage)
			}
			for j := skip; j < len(rows); j++ {
				event := rows[j].Event
				if j+1 == len(rows) {
					event.Cursor = fmt.Sprintf("%s%06d:%013d", prefix, i, offset)
				} else {
					event.Cursor = fmt.Sprintf("%s%06d:%013d:%06d", prefix, i, start, j+1)
				}
				encoded, _ := json.Marshal(event)
				if len(page.Events) >= limit || len(page.Events) > 0 && budget+len(encoded) > 6400 {
					page.HasMore = true
					f.Close()
					return nil
				}
				budget += len(encoded)
				page.Events = append(page.Events, event)
				page.NextCursor = event.Cursor
			}
			skip = 0
		}
		f.Close()
		offset = 0
	}
	return nil
}
