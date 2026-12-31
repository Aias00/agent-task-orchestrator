package cluster

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func contains(v any, secret string) bool {
	switch x := v.(type) {
	case string:
		return strings.Contains(x, secret)
	case []any:
		for _, d := range x {
			if contains(d, secret) {
				return true
			}
		}
	case map[string]any:
		for k, d := range x {
			if strings.Contains(k, secret) || contains(d, secret) {
				return true
			}
		}
	}
	return false
}

func publicTask(b ports.TaskBinding) ports.TaskBinding {
	b.Repository.Root, b.Repository.Key = "", ""
	return b
}

func publicDocument(doc ports.JSONDocument) ports.JSONDocument {
	if len(doc) == 0 {
		return nil
	}
	trimmed := bytes.TrimSpace(doc)
	if len(trimmed) == 0 {
		return doc
	}
	switch trimmed[0] {
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(trimmed, &obj) == nil && obj != nil {
			for k, v := range obj {
				switch strings.ToLower(k) {
				case "path", "repo", "spec_directory", "root", "key", "repo_root", "repo_key", "worktree_path", "worktree", "previous_worktree", "cwd":
					var value string
					if json.Unmarshal(v, &value) == nil && strings.HasPrefix(value, "/") {
						obj[k] = json.RawMessage(`"[host-path]"`)
						continue
					}
				case "recovery_token", "controller_token", "token_sha256", "origin_session_id", "native_thread_id", "native_turn_id", "quota_binding":
					delete(obj, k)
					continue
				}
				obj[k] = publicDocument(v)
			}
			data, _ := json.Marshal(obj)
			return data
		}
	case '[':
		var arr []json.RawMessage
		if json.Unmarshal(trimmed, &arr) == nil && arr != nil {
			for i, v := range arr {
				arr[i] = publicDocument(v)
			}
			data, _ := json.Marshal(arr)
			return data
		}
	}
	return doc
}
