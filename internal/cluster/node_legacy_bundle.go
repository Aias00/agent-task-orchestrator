package cluster

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (n *Node) legacyBundle(ctx context.Context, b ports.NodeBinding, p ports.ParentSnapshot, ex ports.ChildExecution, op string, payload map[string]any) (any, error) {
	bad := contract.Error(ports.ErrUsage, &p.Task.ID)
	source, sourceOK := payload["source"].(string)
	id, idOK := payload["bundle_id"].(string)
	if !sourceOK || source != IntegrationSource && !contract.ValidToken(source) || !idOK || !contract.ValidSHA(ports.SHA256(id)) {
		return nil, bad
	}
	manifest, sourceSite, err := expectedBundle(p, ex, source)
	if err != nil || manifest.ID != ports.SHA256(id) {
		if err != nil {
			return nil, err
		}
		return nil, invalidBundle()
	}
	repo := p.Definition.NodeRepositories[b.Node]
	if current, ok := n.Repositories[repo.Alias]; !ok || current != repo {
		return nil, contract.Error(ports.ErrBindingChanged, &p.Task.ID)
	}
	var offset int64
	if op == "workflow_bundle_read" || op == "workflow_bundle_receive" {
		if value, exists := payload["offset"]; exists {
			num, ok := value.(json.Number)
			if !ok {
				return nil, bad
			}
			offset, err = num.Int64()
			if err != nil || offset < 0 {
				return nil, bad
			}
		}
	}
	switch op {
	case "workflow_bundle_read":
		if (len(payload) != 2 && len(payload) != 3) || (len(payload) == 3 && payload["offset"] == nil) || sourceSite != b.Node {
			return nil, bad
		}
		if status, err := n.Parent.Bundles.CheckBundle(ctx, repo, *manifest, true); err != nil || !status.Published {
			if err != nil {
				return nil, err
			}
			return nil, invalidBundle()
		}
		part, err := n.Parent.Bundles.ReadBundle(ctx, *manifest, offset)
		return map[string]any{"bundle_id": id, "offset": part.Offset, "data": base64.StdEncoding.EncodeToString(part.Data),
			"sha256": part.Digest, "next_offset": part.NextOffset}, err
	case "workflow_bundle_status":
		if len(payload) != 2 {
			return nil, bad
		}
		status, err := n.Parent.Bundles.CheckBundle(ctx, repo, *manifest, false)
		return map[string]any{"published": status.Published}, err
	case "workflow_bundle_receive":
		encoded, dataOK := payload["data"].(string)
		sha, shaOK := payload["sha256"].(string)
		if len(payload) != 5 || payload["offset"] == nil || !dataOK || len(encoded) > base64.StdEncoding.EncodedLen(BundleChunkBytes) ||
			!shaOK || !contract.ValidSHA(ports.SHA256(sha)) {
			return nil, bad
		}
		data, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil {
			return nil, invalidBundle()
		}
		status, err := n.ReceiveBundle(ctx, b, ports.BundleReceiveRequest{BundleReadRequest: ports.BundleReadRequest{
			Fence: ex.Control, Source: source, BundleID: manifest.ID, Offset: offset,
		}, Chunk: ports.BundleChunk{Offset: offset, Data: data, Digest: ports.SHA256(sha)}})
		return map[string]any{"received": status.NextOffset}, err
	case "workflow_bundle_publish":
		if len(payload) != 2 {
			return nil, bad
		}
		_, err := n.PublishBundle(ctx, b, ports.BundleReadRequest{Fence: ex.Control, Source: source, BundleID: manifest.ID})
		return map[string]any{"bundle_id": id, "commit": manifest.Commit, "tree": manifest.Tree}, err
	default:
		return nil, bad
	}
}

func legacyBundleExecution(p ports.ParentSnapshot, name string, f *ports.ParentFence) (ports.ChildExecution, error) {
	var lease *ports.TaskLease
	if f != nil {
		lease = &ports.TaskLease{TaskID: f.ParentID, Owner: f.Owner, Epoch: f.Fence}
	}
	return parent.Execution(p, name, lease)
}
