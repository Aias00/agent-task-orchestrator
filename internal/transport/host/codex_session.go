package host

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func verifyCodexSession(ctx context.Context, home, id string) (bool, error) {
	root, err := filepath.EvalSymlinks(home)
	if err != nil {
		return false, err
	}
	paths, err := filepath.Glob(filepath.Join(root, "state_*.sqlite"))
	if err != nil {
		return false, err
	}
	slices.Reverse(paths)
	var unavailable error
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !regularUnder(root, path) {
			continue
		}
		loc := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout%282000%29"}
		db, err := sql.Open("sqlite", loc.String())
		if err != nil {
			unavailable = err
			continue
		}
		var rollout string
		err = db.QueryRowContext(ctx, "SELECT rollout_path FROM threads WHERE id=?", id).Scan(&rollout)
		_ = db.Close()
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			unavailable = err
			continue
		}
		if regularUnder(root, rollout) && codexHeaderMatches(rollout, id) {
			return true, nil
		}
	}
	return false, unavailable
}

func regularUnder(root, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != filepath.Clean(path) {
		return false
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	fi, err := os.Stat(real)
	return err == nil && fi.Mode().IsRegular()
}

func codexHeaderMatches(path, id string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	lines.Buffer(make([]byte, 4096), 8<<20)
	var h struct {
		Type    string `json:"type"`
		Payload struct {
			ID string `json:"id"`
		} `json:"payload"`
	}
	return lines.Scan() && json.Unmarshal(lines.Bytes(), &h) == nil && h.Type == "session_meta" && h.Payload.ID == id
}

var submissionUUID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func SubmissionOrigin(ctx context.Context, caller ports.Caller) (ports.SubmissionOrigin, error) {
	origin := ports.SubmissionOrigin{Kind: string(caller.Origin)}
	if caller.Origin != ports.OriginCLI {
		return origin, nil
	}
	kind := strings.ToLower(strings.TrimSpace(os.Getenv("ATO_SUBMISSION_KIND")))
	thread := strings.ToLower(strings.TrimSpace(os.Getenv("CODEX_THREAD_ID")))
	switch {
	case kind == "cursor":
		origin.Kind = "cursor"
	case kind == "agy" || kind == "" && os.Getenv("ANTIGRAVITY_CONVERSATION_ID") != "":
		origin.Kind = "agy"
	case kind == "codex" || kind == "" && thread != "":
		origin.Kind = "codex"
		if submissionUUID.MatchString(thread) {
			if ok, _ := verifyCodexSession(ctx, privateHome("CODEX_HOME", ".codex"), thread); ok {
				origin.SessionID = &thread
			}
		}
	}
	return origin, nil
}
