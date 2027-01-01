// Package validate performs shallow transport argument checks shared by every surface.
package validate

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

// StrictObject parses a JSON object and rejects duplicate keys at any depth.
func StrictObject(data []byte) (map[string]any, error) {
	return contract.ParseObject(data, ports.ErrInvalidJSON)
}

// Arguments validates a local REST request.
func Arguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	return arguments(op, args, contract.ArgumentSurface{})
}

func DeploymentArguments(op ports.Operation, args map[string]any, localCLI, mcp bool) (map[string]any, error) {
	return arguments(op, args, contract.ArgumentSurface{Enrolled: true, LocalCLI: localCLI, MCP: mcp})
}

func ClusterArguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	return arguments(op, args, contract.ArgumentSurface{Cluster: true})
}

func MCPArguments(op ports.Operation, args map[string]any, cluster bool) (map[string]any, error) {
	return arguments(op, args, contract.ArgumentSurface{Cluster: cluster, MCP: true})
}

func LocalCLIArguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	return arguments(op, args, contract.ArgumentSurface{LocalCLI: true})
}

func arguments(op ports.Operation, args map[string]any, surface contract.ArgumentSurface) (map[string]any, error) {
	out := maps.Clone(args)
	if op == ports.OpExecutionBoard {
		_, err := ExecutionBoardQuery(out)
		return out, err
	}
	if catalog.IsResourceOperation(op) {
		return resourceArguments(op, out)
	}
	if err := contract.CheckArguments(op, out, surface); err != nil {
		return nil, err
	}
	if err := checkCombinations(op, out); err != nil {
		return nil, err
	}
	return out, nil
}

func checkCombinations(op ports.Operation, args map[string]any) error {
	switch op {
	case ports.OpGithubPREvidence:
		if args["refresh"] == true || args["request_id"] != nil {
			return usage()
		}
	case ports.OpGithubPRRefresh:
		if args["refresh"] != true {
			return usage()
		}
	case ports.OpWorkerVersions:
		if args["refresh"] == true && args["node"] == nil {
			return usage()
		}
	case ports.OpWorkerVersionPreview, ports.OpWorkerVersionUpgrade, ports.OpWorkerVersionStatus:
		return contract.ValidateWorkerVersionRequest(op, WorkerVersionRequest(args))
	case ports.OpRepositoryProvision:
		remote, err := contract.ManagedRemote(args["remote"].(string))
		if err != nil {
			return err
		}
		args["remote"] = remote
	case ports.OpList:
		if args["local_repo_path"] != nil && args["repo"] != nil {
			return usage()
		}
	case ports.OpTaskSurface:
		if args["cursor"] != nil && args["details"] != true {
			return usage()
		}
	case ports.OpDiff, ports.OpTrace, ports.OpEvidence:
		return diffArguments(op, args)
	case ports.OpResume:
		delete(args, "timeout_seconds")
	case ports.OpInputAdd:
		if args["withdraw_input_id"] == nil {
			if args["text"] == nil {
				return usage()
			}
		} else if args["text"] != nil || args["materials"] != nil || args["source_ref"] != nil || args["supersedes_input_id"] != nil {
			return usage()
		}
	case ports.OpReceipts:
		if args["receipt_id"] != nil && (args["cursor"] != nil || args["limit"] != nil) {
			return usage()
		}
	case ports.OpAccept:
		product, run, generation, input := args["product_id"], args["run_id"], args["generation"], args["input_sha256"]
		if (product == nil) != (run == nil) || generation != nil && product == nil || input != nil && generation == nil {
			return usage()
		}
	case ports.OpCleanup:
		if args["confirm"] != true {
			return usage()
		}
	}
	return nil
}

func diffArguments(op ports.Operation, args map[string]any) error {
	if op == ports.OpEvidence {
		if args["section"] == string(ports.EvidenceMergePreview) {
			for key := range args {
				switch key {
				case "task_id", "child_task_id", "section", "preview_mode", "preview_cache", "left", "right", "base_oid":
				default:
					return usage()
				}
			}
			if v, ok := args["base_oid"].(string); ok && !contract.ValidOID(ports.GitOID(v)) {
				return usage()
			}
			if args["preview_mode"] == "pair" {
				for _, key := range []string{"left", "right"} {
					value, ok := args[key].(string)
					if !ok || !contract.ValidID(value, "task") && !contract.ValidOID(ports.GitOID(value)) {
						return usage()
					}
				}
				if args["left"] == args["right"] {
					return usage()
				}
			} else if args["left"] != nil || args["right"] != nil || args["base_oid"] != nil ||
				args["preview_mode"] == "scope" && args["preview_cache"] != nil {
				return usage()
			}
			return nil
		}
		for _, key := range []string{"preview_mode", "preview_cache", "left", "right", "base_oid"} {
			if args[key] != nil {
				return usage()
			}
		}
	}
	run, attempt := args["run_id"] != nil, args["attempt"] != nil
	if op == ports.OpDiff || args["section"] == "diff" {
		if run != attempt {
			return usage()
		}
		if attempt {
			for key := range args {
				switch key {
				case "task_id", "child_task_id", "section", "run_id", "attempt", "stat":
				default:
					return usage()
				}
			}
			return nil
		}
	} else if attempt {
		return usage()
	}
	if op == ports.OpDiff {
		return nil
	}
	if (args["check_id"] != nil || args["wait_seconds"] != nil) && args["section"] != "checks" {
		return usage()
	}
	return normalizeTimeline(op, args)
}

func usage() error {
	return &ports.APIError{Code: ports.ErrUsage, Message: "Invalid command arguments."}
}

func requireText(m map[string]any, k string) (string, error) {
	v, ok := m[k]
	if !ok {
		return "", usage()
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return "", usage()
	}
	m[k] = s
	return s, nil
}

func requireIntRange(m map[string]any, k string, min, max int64) (int64, error) {
	v, ok := m[k]
	if !ok {
		return 0, usage()
	}
	n, err := asInt(v)
	if err != nil || n < min || n > max {
		return 0, usage()
	}
	m[k] = n
	return n, nil
}

func asInt(v any) (int64, error) {
	switch t := v.(type) {
	case int64:
		return t, nil
	case int:
		return int64(t), nil
	case float64:
		if t != math.Trunc(t) || t < -0x1p63 || t >= 0x1p63 {
			return 0, fmt.Errorf("non-int")
		}
		return int64(t), nil
	case json.Number:
		return strconv.ParseInt(string(t), 10, 64)
	case string:
		return strconv.ParseInt(t, 10, 64)
	default:
		return 0, fmt.Errorf("bad type")
	}
}
