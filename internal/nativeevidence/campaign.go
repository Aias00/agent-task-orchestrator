package nativeevidence

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const marker = "native-codex-mcp-ok\n"

var readTools = []string{"ato_repositories", "ato_list", "ato_status", "ato_diff", "ato_trace", "ato_reviews", "ato_inbox"}

type intent struct {
	Arguments  json.RawMessage `json:"arguments"`
	PreparedAt float64         `json:"prepared_at"`
}

func verifyCampaign(ctx context.Context, dir string, doc manifest, artifacts map[string]string) error {
	calls, err := verifySessions(doc.Sessions, artifacts)
	if err != nil {
		return err
	}
	real, err := readJSON[intent](artifacts["real-submit.intent.json"])
	if err != nil {
		return err
	}
	for _, session := range doc.Sessions {
		if real.PreparedAt <= 0 || real.PreparedAt >= session.Started {
			return fmt.Errorf("Intent persisted too late")
		}
	}
	var submissions []nativeCall
	for _, name := range []string{"stdio-submit", "http-replay"} {
		rows := toolCalls(calls[name], "ato_submit")
		if len(rows) != 1 || !sameArguments(rows[0].Arguments, real.Arguments) {
			return fmt.Errorf("Replay arguments differ")
		}
		data, err := decodeData[struct {
			TaskID string `json:"task_id"`
		}](rows[0])
		if err != nil || doc.RealTaskID == "" || data.TaskID != doc.RealTaskID {
			return fmt.Errorf("Replay task differs")
		}
		submissions = append(submissions, rows[0])
	}

	synthetic, err := readJSON[intent](artifacts["synthetic-submit.intent.json"])
	if err != nil {
		return err
	}
	if err := verifyState(ctx, artifacts, "state", doc.RealTaskID, real, submissions); err != nil {
		return err
	}
	if err := verifyRealWorker(dir, artifacts, calls); err != nil {
		return err
	}
	if err := verifyState(ctx, artifacts, "synthetic", doc.SyntheticTaskID, synthetic, calls["http-lifecycle"]); err != nil {
		return err
	}
	if err := verifyAuthority(artifacts["authority.json"]); err != nil {
		return err
	}
	return verifyCleanup(ctx, artifacts["cleanup.json"])
}

func verifySessions(sessions []session, artifacts map[string]string) (map[string][]nativeCall, error) {
	byTransport := make(map[string][]nativeCall)
	byName := make(map[string][]nativeCall)
	for _, session := range sessions {
		name := session.Name
		if session.Transport != sessionTransports[name] {
			return nil, fmt.Errorf("Mislabelled native transport: %s", name)
		}
		if err := verifyClientConfig(artifacts[name+".config.json"], session.Transport); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		calls, err := nativeCalls(artifacts[name+".jsonl"])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if !hasTools(calls, session.Expected) {
			return nil, fmt.Errorf("Missing native operation: %s", name)
		}
		byTransport[session.Transport] = append(byTransport[session.Transport], calls...)
		byName[name] = calls
	}
	required := append(slices.Clone(readTools), "ato_validate", "ato_submit")
	for _, transport := range []string{"stdio", "http"} {
		if !hasTools(byTransport[transport], required) {
			return nil, fmt.Errorf("Missing successful native tools on %s", transport)
		}
	}
	return byName, nil
}

func verifyClientConfig(path, transport string) error {
	type server struct {
		URL            string          `json:"url"`
		BearerTokenEnv string          `json:"bearer_token_env_var"`
		HTTPHeaders    json.RawMessage `json:"http_headers"`
		Args           []string        `json:"args"`
	}
	cfg, err := readJSON[struct {
		Servers map[string]server `json:"mcp_servers"`
	}](path)
	if err != nil {
		return err
	}
	ato := cfg.Servers["ato"]
	if transport == "http" {
		if !strings.HasPrefix(ato.URL, "http://127.0.0.1:") ||
			ato.BearerTokenEnv != "ATO_SERVER_TOKEN_BOT" || len(ato.HTTPHeaders) != 0 {
			return fmt.Errorf("HTTP env bearer config missing")
		}
	} else if len(ato.Args) < 2 || !slices.Equal(ato.Args[:2], []string{"mcp", "--stdio"}) {
		return fmt.Errorf("Not the stdio CLI")
	}
	return nil
}

func hasTools(calls []nativeCall, names []string) bool {
	for _, name := range names {
		if !slices.ContainsFunc(calls, func(call nativeCall) bool { return call.Tool == name }) {
			return false
		}
	}
	return true
}

func toolCalls(calls []nativeCall, name string) []nativeCall {
	var found []nativeCall
	for _, call := range calls {
		if call.Tool == name {
			found = append(found, call)
		}
	}
	return found
}

func sameArguments(a, b json.RawMessage) bool {
	left, leftErr := contract.CanonicalJSON(ports.JSONDocument(a))
	right, rightErr := contract.CanonicalJSON(ports.JSONDocument(b))
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

func decodeData[T any](call nativeCall) (T, error) {
	var data T
	if len(call.Data) == 0 || call.Data[0] != '{' {
		return data, fmt.Errorf("missing %s data", call.Tool)
	}
	return data, json.Unmarshal(call.Data, &data)
}

func verifyRealWorker(dir string, artifacts map[string]string, calls map[string][]nativeCall) error {
	content, err := os.ReadFile(artifacts["marker.txt"])
	if err != nil || string(content) != marker {
		return fmt.Errorf("Marker evidence differs")
	}
	var logs []string
	runtimeDir := filepath.Join(dir, "state", "runtime")
	if err := filepath.WalkDir(runtimeDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && entry.Name() == "stdout.jsonl" {
			logs = append(logs, path)
		}
		return nil
	}); err != nil || len(logs) != 1 {
		return fmt.Errorf("Expected exactly one real worker")
	}
	rel, err := filepath.Rel(dir, logs[0])
	if err != nil {
		return err
	}
	path, hashed := artifacts[filepath.ToSlash(rel)]
	if !hashed {
		return fmt.Errorf("Unhashed/missing required evidence: %s", rel)
	}
	if err := readTurn(path, nil); err != nil {
		return fmt.Errorf("No successful native worker turn: %w", err)
	}
	for _, name := range []string{"stdio-final", "http-replay"} {
		statusCalls := toolCalls(calls[name], "ato_status")
		if len(statusCalls) == 0 {
			return fmt.Errorf("Controller did not read final checks")
		}
		type check struct {
			State string `json:"state"`
		}
		status, err := decodeData[struct {
			Status                 string `json:"status"`
			CompletionNotification struct {
				State string `json:"state"`
			} `json:"completion_notification"`
			Checks []check `json:"checks"`
		}](statusCalls[0])
		if err != nil {
			return err
		}
		if status.CompletionNotification.State != "unsupported" {
			return fmt.Errorf("Unexpected native push binding")
		}
		if status.Status != "completed" || status.Checks == nil ||
			slices.ContainsFunc(status.Checks, func(c check) bool { return c.State != "passed" }) {
			return fmt.Errorf("Controller did not read final checks")
		}
		diffCalls := toolCalls(calls[name], "ato_diff")
		if len(diffCalls) == 0 || !bytes.Contains(diffCalls[0].Data, []byte("marker.txt")) {
			return fmt.Errorf("Controller did not observe marker diff")
		}
	}
	return nil
}

type denial struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func verifyAuthority(path string) error {
	type principal struct {
		Tools        []string `json:"tools"`
		AnswerDenial denial   `json:"answer_denial"`
		SubmitDenial denial   `json:"submit_denial"`
	}
	authority, err := readJSON[struct {
		MissingBearer int       `json:"missing_bearer"`
		WrongBearer   int       `json:"wrong_bearer"`
		Reader        principal `json:"READER"`
		Bot           principal `json:"BOT"`
	}](path)
	if err != nil {
		return err
	}
	if authority.MissingBearer != 401 || authority.WrongBearer != 401 {
		return fmt.Errorf("HTTP auth not enforced")
	}
	set := func(names []string) map[string]bool {
		out := make(map[string]bool, len(names))
		for _, name := range names {
			out[name] = true
		}
		return out
	}
	if !maps.Equal(set(authority.Reader.Tools), set(readTools)) {
		return fmt.Errorf("Read principal tools mismatch")
	}
	if authority.Reader.AnswerDenial.Error.Code != "FORBIDDEN" || authority.Bot.AnswerDenial.Error.Code != "FORBIDDEN" {
		return fmt.Errorf("Bot can answer")
	}
	if authority.Reader.SubmitDenial.Error.Code != "FORBIDDEN" {
		return fmt.Errorf("Reader can submit")
	}
	return nil
}

func verifyCleanup(ctx context.Context, path string) error {
	cleanup, err := readJSON[struct {
		CredentialsRemoved  bool `json:"credential_copies_removed"`
		TempRemoved         bool `json:"temp_removed"`
		LiveConfigUnchanged bool `json:"live_config_auth_unchanged"`
		CredentialScanClean bool `json:"credential_scan_clean"`
		Groups              []struct {
			PID    int    `json:"pid"`
			Birth  string `json:"birth"`
			Exited bool   `json:"exited"`
		} `json:"groups"`
		Ports []struct {
			Closed bool `json:"closed"`
		} `json:"ports"`
	}](path)
	if err != nil {
		return err
	}
	if !cleanup.CredentialsRemoved || !cleanup.TempRemoved || !cleanup.LiveConfigUnchanged || !cleanup.CredentialScanClean {
		return fmt.Errorf("Cleanup failed")
	}
	if len(cleanup.Groups) == 0 {
		return fmt.Errorf("Owned process remains")
	}
	inspector := platform.Inspector{}
	for _, group := range cleanup.Groups {
		if !group.Exited {
			return fmt.Errorf("Owned process remains")
		}
		obs, err := inspector.Inspect(ctx, ports.ProcessIdentity{PID: group.PID, Birth: group.Birth})
		if err != nil || (obs.Disposition != ports.ProcessAbsent && obs.Disposition != ports.ProcessExited && obs.Disposition != ports.ProcessOther) {
			return fmt.Errorf("Owned process remains")
		}
		members, err := inspector.Members(ctx, group.PID)
		if err != nil || len(members) != 0 {
			return fmt.Errorf("Owned process remains")
		}
	}
	if len(cleanup.Ports) != 2 || !cleanup.Ports[0].Closed || !cleanup.Ports[1].Closed {
		return fmt.Errorf("Listener cleanup failed")
	}
	return nil
}
