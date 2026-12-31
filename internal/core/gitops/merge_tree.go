package gitops

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type mergeMessage struct {
	kind  string
	paths []string
}

type mergeTreeResult struct {
	tree     ports.GitOID
	conflict bool
	paths    []string
	messages []mergeMessage
}

// Both consumers need the NUL protocol. Landing repair applies its stricter
// text-only policy after parsing the path list and structured messages.
func boundedMergeTree(ctx context.Context, root string, env []string, base, left, right ports.GitOID, limit int64) (mergeTreeResult, error) {
	args := []string{"merge-tree", "--write-tree", "--name-only", "--messages", "-z"}
	if base != "" {
		args = append(args, "--merge-base="+string(base))
	}
	raw, code, err := gitLimit(ctx, root, env, nil, limit, append(args, string(left), string(right))...)
	if code != 0 && code != 1 || code == 0 && err != nil {
		return mergeTreeResult{}, failure(ports.ErrLandingRepairBlocked, "Git could not prepare a bounded merge")
	}
	return parseMergeTree(raw, code)
}

func parseMergeTree(raw []byte, code int) (mergeTreeResult, error) {
	bad := failure(ports.ErrInvalidEvidence, "invalid Git merge record")
	if len(raw) == 0 || raw[len(raw)-1] != 0 || code != 0 && code != 1 {
		return mergeTreeResult{}, bad
	}
	parts := nul(raw)
	tree := ports.GitOID(parts[0])
	if !contract.ValidOID(tree) {
		return mergeTreeResult{}, bad
	}
	end := slices.Index(parts, "")
	if end < 1 || code == 0 && end != 1 {
		return mergeTreeResult{}, bad
	}
	result := mergeTreeResult{tree: tree, conflict: code == 1, paths: parts[1:end]}
	for entries := parts[end+1:]; len(entries) > 0; {
		count, err := strconv.Atoi(entries[0])
		if err != nil || count < 0 || count > len(entries)-3 || entries[count+1] == "" || entries[count+2] == "" {
			return mergeTreeResult{}, bad
		}
		record := mergeMessage{kind: entries[count+1], paths: entries[1 : count+1]}
		if slices.Contains(record.paths, "") || code == 0 && strings.HasPrefix(record.kind, "CONFLICT") {
			return mergeTreeResult{}, bad
		}
		result.messages = append(result.messages, record)
		entries = entries[count+3:]
	}
	return result, nil
}
