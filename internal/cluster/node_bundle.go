package cluster

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func expectedBundle(p ports.ParentSnapshot, dest ports.ChildExecution, source string) (*ports.BundleManifest, ports.NodeID, error) {
	bad := contract.Error(ports.ErrInvalidEvidence, &p.Task.ID)
	m, err := parent.ReadManifest(dest.Manifest.Document)
	if err != nil {
		return nil, "", err
	}
	if source == IntegrationSource {
		if dest.Child.Task.Kind != ports.FinalTask || p.Definition.Integration == nil || m.Integrated == nil || m.InputTree == nil {
			return nil, "", bad
		}
		base, err := parent.EncodeManifest(m, nil)
		if err != nil {
			return nil, "", err
		}
		b := m.Integrated
		want := ports.BundleBinding{ParentID: p.Task.ID, ChildName: parent.Final, TaskID: dest.Child.Task.ID, Generation: dest.Child.Generation, InputSHA: base.Digest}
		if !sameBinding(bindingWire(b.Binding), bindingWire(want)) || b.Base != p.Definition.Spec.Base || b.Commit != m.Base || b.Tree != *m.InputTree {
			return nil, "", bad
		}
		if err := verifyBundleParent(p, *b); err != nil {
			return nil, "", err
		}
		return b, *p.Definition.Integration, nil
	}
	ch, err := childSnapshot(p, source)
	if err != nil {
		return nil, "", err
	}
	if ch.State != "passed" || ch.Artifact == nil || ch.Manifest == nil || ch.RunID == nil {
		return nil, "", contract.Error(ports.ErrChecksRequired, &p.Task.ID)
	}
	current := ch.Artifact
	fields, err := record.Decode[record.Object](string(ch.Document))
	if err != nil {
		return nil, "", err
	}
	artifact := record.Get[record.Object](fields, "artifact")
	b, err := parent.ReadBundle(artifact["bundle"])
	if err != nil {
		return nil, "", err
	}
	for _, dep := range m.Dependencies {
		if dep.ChildName != source {
			continue
		}
		genMatches := dep.Generation == ch.Generation
		for _, scope := range record.Get[[]record.Object](record.Get[record.Object](record.Object{"manifest": m.Document}, "manifest"), "dependencies") {
			if record.Get[string](scope, "node") == source && len(scope["generation"]) == 0 {
				// Historical manifests encoded generation in the original bundle binding.
				genMatches = b.Binding.Generation == ch.Generation
			}
		}
		if dep.Bundle == nil || dep.Bundle.ID != b.ID || dep.RunID != *ch.RunID || dep.TaskID != ch.Task.ID || !genMatches ||
			dep.ProductID != current.ProductID || dep.Commit != current.Commit || dep.Tree != current.Tree ||
			b.Base != p.Definition.Spec.Base || b.Commit != dep.Commit || b.Tree != dep.Tree {
			return nil, "", bad
		}
		want := ports.BundleBinding{ParentID: p.Task.ID, ChildName: source, TaskID: ch.Task.ID, Generation: ch.Generation,
			RunID: ch.RunID, InputSHA: ch.Manifest.Digest, ProductID: &current.ProductID}
		if !sameBinding(bindingWire(b.Binding), bindingWire(want)) {
			return nil, "", bad
		}
		if err := verifyBundleParent(p, *b); err != nil {
			return nil, "", err
		}
		node, err := site(p, source, false)
		return b, node, err
	}
	return nil, "", contract.Error(ports.ErrNotFound, &p.Task.ID)
}

func verifyBundleParent(p ports.ParentSnapshot, b ports.BundleManifest) error {
	m, err := record.Decode[record.Object](string(b.Document))
	if err != nil {
		return err
	}
	binding := record.Get[record.Object](m, "binding")
	if len(binding["parent_task_id"]) > 0 && (record.Get[ports.SHA256](binding, "parent_spec_sha256") != p.Definition.Digest ||
		record.Get[ports.RepoAlias](binding, "repo") != p.Task.Repository.Alias) {
		return contract.Error(ports.ErrInvalidEvidence, &p.Task.ID)
	}
	_, err = parseBundle(b)
	return err
}

// withBundle reconstructs the authorization from the current DAG and the
// receiver's pinned incarnation. No endpoint accepts a caller's manifest.
func (n *Node) withBundle(ctx context.Context, identity ports.NodeBinding, r ports.BundleReadRequest, source bool, fn func(ports.Repository, ports.BundleManifest) error) error {
	if err := n.verifyBinding(identity, false); err != nil {
		return err
	}
	if n.Parent == nil {
		return contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	f := r.Fence
	// A read can be served by a dependency's node. The PG fence verifies that
	// node against a second, source-member binding below.
	if source {
		p, err := n.Parent.Authority.Parent(ctx, f.ParentID)
		if err != nil {
			return err
		}
		dst, err := parent.Execution(p, f.ChildName, &ports.TaskLease{TaskID: f.ParentID, Owner: f.Owner, Epoch: f.Fence})
		if err != nil {
			return err
		}
		if !sameParentFence(dst.Control, f) || p.Stop {
			return contract.Error(ports.ErrLeaseLost, &f.ParentID)
		}
		b, site, err := expectedBundle(p, dst, r.Source)
		if err != nil {
			return err
		}
		if site != identity.Node || b.ID != r.BundleID {
			return contract.Error(ports.ErrForbidden, nil)
		}
		sf := f
		if r.Source != IntegrationSource {
			ch, e := childSnapshot(p, r.Source)
			if e != nil {
				return e
			}
			sf.ChildName, sf.RunID, sf.Generation, sf.ManifestSHA = r.Source, ch.RunID, ch.Generation, &ch.Manifest.Digest
		}
		fenced, err := n.Parent.Authority.FenceParent(ctx, sf, identity)
		if err != nil {
			return err
		}
		current, err := parent.Execution(fenced, f.ChildName, &ports.TaskLease{TaskID: f.ParentID, Owner: f.Owner, Epoch: f.Fence})
		if err != nil {
			return err
		}
		if fenced.Stop || !sameParentFence(current.Control, f) {
			return contract.Error(ports.ErrLeaseLost, &f.ParentID)
		}
		verified, _, err := expectedBundle(fenced, current, r.Source)
		if err != nil || verified.ID != b.ID {
			return invalidBundle()
		}
		repo := fenced.Definition.NodeRepositories[site]
		localRepo, lookupErr := n.lookupRepository(ctx, repo.Alias)
		if lookupErr != nil || localRepo != repo {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
		return fn(repo, *verified)
	}
	p, ex, err := n.childView(ctx, identity, f, r.Source != IntegrationSource, false)
	if err != nil {
		return err
	}
	if ex.Child.State != "preparing" && ex.Child.State != "reserved" && ex.Child.State != "launching" && ex.Child.State != "resuming" {
		return contract.Error(ports.ErrStaleRequest, &f.ParentID)
	}
	b, _, err := expectedBundle(p, ex, r.Source)
	if err != nil {
		return err
	}
	if b.ID != r.BundleID {
		return invalidBundle()
	}
	return fn(ex.Frozen.Repo, *b)
}

func sameParentFence(a, b ports.ParentFence) bool {
	return a.ParentID == b.ParentID && a.ChildName == b.ChildName && a.Owner == b.Owner && a.Fence == b.Fence &&
		a.ControlEpoch == b.ControlEpoch && a.Generation == b.Generation && equal(a.RunID, b.RunID) && equal(a.ManifestSHA, b.ManifestSHA)
}

func (n *Node) ReadBundle(ctx context.Context, b ports.NodeBinding, r ports.BundleReadRequest) (ports.BundleChunk, error) {
	var out ports.BundleChunk
	err := n.withBundle(ctx, b, r, true, func(_ ports.Repository, m ports.BundleManifest) error {
		var e error
		out, e = n.Parent.Bundles.ReadBundle(ctx, m, r.Offset)
		return e
	})
	return out, err
}

func (n *Node) ReceiveBundle(ctx context.Context, b ports.NodeBinding, r ports.BundleReceiveRequest) (ports.BundleStatus, error) {
	var out ports.BundleStatus
	if r.Offset != r.Chunk.Offset {
		return out, invalidBundle()
	}
	lock, err := n.childLock(ctx, b, r.Fence)
	if err != nil {
		return out, err
	}
	defer lock.Release()
	err = n.withChild(ctx, r.Fence, r.Source != IntegrationSource, false, false, func(c context.Context, p ports.ParentSnapshot, ex ports.ChildExecution) error {
		if ex.Child.State != "preparing" && ex.Child.State != "reserved" && ex.Child.State != "launching" && ex.Child.State != "resuming" {
			return contract.Error(ports.ErrStaleRequest, &r.Fence.ParentID)
		}
		manifest, _, err := expectedBundle(p, ex, r.Source)
		if err != nil {
			return err
		}
		if manifest.ID != r.BundleID {
			return invalidBundle()
		}
		out, err = n.Parent.Bundles.ReceiveBundle(c, *manifest, r.Chunk)
		return err
	})
	return out, err
}

func (n *Node) PublishBundle(ctx context.Context, b ports.NodeBinding, r ports.BundleReadRequest) (ports.BundleStatus, error) {
	var out ports.BundleStatus
	err := n.withBundle(ctx, b, r, false, func(repo ports.Repository, m ports.BundleManifest) error {
		integration := r.Source != IntegrationSource
		wrapped := context.WithValue(ctx, bundlePublishKey{}, bundlePublishFence(func(c context.Context, commit func(context.Context) error) error {
			return n.withChild(c, r.Fence, integration, false, false, func(fenced context.Context, p ports.ParentSnapshot, ex ports.ChildExecution) error {
				current, _, err := expectedBundle(p, ex, r.Source)
				if err != nil || current.ID != m.ID {
					return invalidBundle()
				}
				return commit(fenced)
			})
		}))
		var e error
		out, e = n.Parent.Bundles.PublishBundle(wrapped, repo, m)
		return e
	})
	return out, err
}

func (n *Node) BundleStatus(ctx context.Context, b ports.NodeBinding, r ports.BundleReadRequest) (ports.BundleStatus, error) {
	var out ports.BundleStatus
	err := n.withBundle(ctx, b, r, false, func(repo ports.Repository, m ports.BundleManifest) error {
		var e error
		out, e = n.Parent.Bundles.CheckBundle(ctx, repo, m, false)
		return e
	})
	return out, err
}

type bundlePublishKey struct{}
type bundlePublishFence func(context.Context, func(context.Context) error) error

func publishImport(ctx context.Context, repo ports.Repository, ref string, commit ports.GitOID) error {
	write := func(c context.Context) error { return publishRef(c, repo.Root, ref, commit) }
	if fence, ok := ctx.Value(bundlePublishKey{}).(bundlePublishFence); ok {
		return fence(ctx, write)
	}
	return write(ctx)
}
