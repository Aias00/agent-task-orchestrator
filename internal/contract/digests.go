package contract

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func RequestKeyDigest(key ports.RequestKey) ports.SHA256 { return SHA256([]byte(key)) }

func LocalRequestDigest(operation ports.Operation, args ports.JSONDocument, repo *ports.Repository) (ports.JSONDocument, ports.SHA256, error) {
	raw, err := parseObject(args, ports.ErrUsage)
	if err != nil {
		return nil, "", err
	}
	delete(raw, "request_id")
	if repo != nil {
		raw["repository_binding"] = object{"root": repo.Root, "key": repo.Key}
	}
	doc, err := Encode(raw)
	if err != nil {
		return nil, "", err
	}
	digest, err := Digest(object{"operation": operation, "arguments": doc})
	return doc, digest, err
}

func ParentSubmissionDigest(repo ports.Repository, raw ports.JSONDocument, directory string) (ports.SHA256, error) {
	var specDirectory *string
	if directory != "" {
		specDirectory = &directory
	}
	return Digest(object{"repo": repo.Root, "repo_key": repo.Key, "spec": raw, "spec_directory": specDirectory})
}

func ClusterParentSubmissionDigest(alias ports.RepoAlias, raw ports.JSONDocument) (ports.SHA256, error) {
	return Digest(object{"repo": alias, "spec": raw})
}

func ClusterCommandDigest(task ports.TaskID, kind string, version int64, payload ports.JSONDocument) (ports.SHA256, error) {
	return Digest(object{"task_id": task, "kind": kind, "version": version, "payload": payload})
}

// CheckReceiptDigest hashes the ordered invocations witnessed for a new
// receipt. For persisted historical rows, use the original Proof.ReceiptID.
func CheckReceiptDigest(task ports.TaskID, criterion, state string, invocations []ports.CheckInvocation) (ports.SHA256, error) {
	rows := make([]object, 0, len(invocations))
	for _, invocation := range invocations {
		rows = append(rows, object{"argv": invocation.Argv, "returncode": invocation.ExitCode, "passed": invocation.Passed})
	}
	return Digest(object{"task_id": task, "criterion_id": criterion, "state": state, "invocations": rows})
}

// CheckEvidenceDigest preserves historical receipt IDs for unprotected specs.
// A protected receipt covers the specific execution and candidate it observed.
func CheckEvidenceDigest(spec ports.FrozenSpec, batch ports.ProofBinding, receipt ports.CheckReceipt) (ports.SHA256, error) {
	digest, err := CheckReceiptDigest(batch.TaskID, receipt.Criterion, receipt.State, receipt.Invocations)
	if err != nil || spec.CheckFiles == nil {
		return digest, err
	}
	if !ValidSHA(spec.Digest) || !ValidSHA(spec.CheckFiles.Digest) || batch.RunID == nil ||
		batch.Attempt == nil || *batch.Attempt < 1 || batch.ProductID == nil || !ValidProduct(*batch.ProductID) {
		return "", Error(ports.ErrInvalidEvidence, &batch.TaskID)
	}
	return Digest(object{"version": 1, "result_sha256": digest, "spec_sha256": spec.Digest,
		"check_files_sha256": spec.CheckFiles.Digest, "run_id": batch.RunID, "attempt": batch.Attempt, "product_id": batch.ProductID})
}

func ProductChecksDigest(receiptIDs []string) (ports.SHA256, error) {
	if receiptIDs == nil {
		receiptIDs = []string{}
	}
	return Digest(receiptIDs)
}

func ProductID(digest ports.SHA256) (ports.ProductID, error) {
	if !ValidSHA(digest) {
		return "", Error(ports.ErrInvalidEvidence, nil)
	}
	return ports.ProductID("product-" + digest), nil
}

func HostGitProductID(base ports.GitOID, rows [][]string) (ports.ProductID, error) {
	if rows == nil {
		rows = [][]string{}
	}
	digest, err := Digest([]any{"host-git-v1", base, rows})
	if err != nil {
		return "", err
	}
	return ProductID(digest)
}

func WorktreeFingerprint(head ports.GitOID, index []byte, entries ports.JSONDocument) (ports.SHA256, error) {
	return Digest(object{"head": head, "index": SHA256(index), "entries": entries})
}

// WorkerContractView returns the structured worker portion of the frozen
// contract, including full argv. The caller authorizes the worker and records
// this view separately from spec, criteria and rendered prompt digests.
func WorkerContractView(spec ports.FrozenSpec, kind ports.TaskKind) (ports.JSONDocument, error) {
	raw, err := parseObject(spec.Document, ports.ErrStateCorrupt)
	if err != nil {
		return nil, err
	}
	canonical, err := Encode(raw)
	worker, ok := raw["worker_contract"].(object)
	if err != nil || SHA256(canonical) != spec.Digest || !ok || raw["base_ref"] != string(spec.Base) {
		return nil, Error(ports.ErrStateCorrupt, nil)
	}
	if kind != ports.StandaloneTask && kind != ports.ChildTask {
		return nil, Error(ports.ErrTaskControlUnsupported, nil)
	}
	doc := object{"version": 1, "role": kind, "base_commit": spec.Base, "worker_contract": worker,
		"check_execution_authority": "execution_host", "check_cwd": "task_worktree",
		"execution_policy": ports.ObserverOnly, "execution_deadline": nil}
	if guard, exists := raw["guardrails"]; exists {
		doc["guardrails"] = guard
	}
	addCheckFilesPreview(doc, spec)
	return Encode(doc)
}

// ClusterRequestDigest keeps operation and principal in the authority's
// request namespace while hashing the remaining arguments only.
func ClusterRequestDigest(args ports.JSONDocument) (ports.JSONDocument, ports.SHA256, error) {
	raw, err := parseObject(args, ports.ErrUsage)
	if err != nil {
		return nil, "", err
	}
	delete(raw, "request_id")
	doc, err := Encode(raw)
	if err != nil {
		return nil, "", err
	}
	return doc, SHA256(doc), nil
}
