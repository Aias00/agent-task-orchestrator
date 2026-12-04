package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	bundleFormat     = "ato-parent-task-bundle-v1"
	MaxBundleBytes   = 32 << 20
	BundleChunkBytes = 192 << 10
	maxObjectBytes   = 128 << 20
	maxCommits       = 4096
)

type bundleBinding struct {
	Parent     ports.TaskID     `json:"parent_id"`
	Child      string           `json:"child_name"`
	Task       ports.TaskID     `json:"task_id"`
	Generation ports.Generation `json:"generation"`
	Run        *ports.RunID     `json:"run_id"`
	Input      ports.SHA256     `json:"input_sha256"`
	Product    *ports.ProductID `json:"product_id"`
}

type bundleWire struct {
	Format  string        `json:"format"`
	Binding bundleBinding `json:"binding"`
	Commit  ports.GitOID  `json:"commit"`
	Tree    ports.GitOID  `json:"tree"`
	Base    ports.GitOID  `json:"initial_base"`
	Parents []string      `json:"parents"`
	Commits []string      `json:"commits"`
	Length  int64         `json:"bytes"`
	SHA     ports.SHA256  `json:"sha256"`
	Ref     string        `json:"ref"`
}

type legacyBundleBinding struct {
	Parent     ports.TaskID     `json:"parent_task_id"`
	ParentSpec ports.SHA256     `json:"parent_spec_sha256"`
	Alias      ports.RepoAlias  `json:"repo"`
	Name       string           `json:"name"`
	Task       ports.TaskID     `json:"task_id"`
	Generation ports.Generation `json:"generation"`
	Run        *ports.RunID     `json:"run_id"`
	Input      ports.SHA256     `json:"input_sha256"`
	Product    *ports.ProductID `json:"product_id"`
}

func (b legacyBundleBinding) scope() bundleBinding {
	return bundleBinding{b.Parent, b.Name, b.Task, b.Generation, b.Run, b.Input, b.Product}
}

func bindingWire(b ports.BundleBinding) bundleBinding {
	return bundleBinding{b.ParentID, b.ChildName, b.TaskID, b.Generation, b.RunID, b.InputSHA, b.ProductID}
}

func sameBinding(a, b bundleBinding) bool {
	return a.Parent == b.Parent && a.Child == b.Child && a.Task == b.Task && a.Generation == b.Generation &&
		a.Input == b.Input && equal(a.Run, b.Run) && equal(a.Product, b.Product)
}

func equal[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func invalidBundle() error { return contract.Error(ports.ErrInvalidEvidence, nil) }

func validBinding(b bundleBinding) bool {
	return contract.RequireID(string(b.Parent), "task") == nil && contract.RequireID(string(b.Task), "task") == nil &&
		b.Child != "" && b.Generation >= 0 && b.Generation <= 16 && contract.ValidSHA(b.Input) &&
		(b.Run == nil && b.Product == nil || b.Run != nil && contract.RequireID(string(*b.Run), "run") == nil &&
			b.Product != nil && contract.ValidProduct(*b.Product))
}

func canonicalStruct(v any) (ports.JSONDocument, error) {
	doc, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return contract.CanonicalJSON(doc)
}

func parseBundle(m ports.BundleManifest) (bundleWire, error) {
	var w bundleWire
	var fields map[string]json.RawMessage
	canon, err := contract.CanonicalJSON(m.Document)
	if err != nil || contract.SHA256(canon) != m.ID || json.Unmarshal(canon, &fields) != nil || json.Unmarshal(canon, &w) != nil {
		return w, invalidBundle()
	}
	bindingDoc, err := contract.CanonicalJSON(fields["binding"])
	if err != nil {
		return w, invalidBundle()
	}
	var witness any = w.Binding
	if w.Binding.Parent == "" {
		var old legacyBundleBinding
		if json.Unmarshal(bindingDoc, &old) != nil || !contract.ValidSHA(old.ParentSpec) || !contract.ValidAlias(string(old.Alias)) {
			return w, invalidBundle()
		}
		w.Binding = old.scope()
		witness = old
	}
	binding, err := canonicalStruct(witness)
	if err != nil || !bytes.Equal(binding, bindingDoc) {
		return w, invalidBundle()
	}
	if w.Format != bundleFormat || w.Commits == nil || w.Parents == nil ||
		!validBinding(w.Binding) || !sameBinding(w.Binding, bindingWire(m.Binding)) || w.Base != m.Base || w.Commit != m.Commit ||
		w.Tree != m.Tree || w.Ref != m.Ref || w.Length != m.Bytes || w.SHA != m.Digest ||
		!contract.ValidOID(w.Base) || !contract.ValidOID(w.Commit) || !contract.ValidOID(w.Tree) ||
		len(w.Commit) != len(w.Base) || len(w.Tree) != len(w.Base) || !contract.ValidSHA(w.SHA) ||
		w.Length < 0 || w.Length > MaxBundleBytes || (w.Base == w.Commit) != (w.Length == 0) ||
		len(w.Commits) > maxCommits || !slices.IsSorted(w.Commits) || len(w.Parents) > maxCommits {
		return w, invalidBundle()
	}
	expected, err := contract.Encode(map[string]any{"format": w.Format, "binding": ports.JSONDocument(bindingDoc), "commit": w.Commit, "tree": w.Tree,
		"initial_base": w.Base, "parents": w.Parents, "commits": w.Commits, "bytes": w.Length, "sha256": w.SHA, "ref": w.Ref})
	if err != nil || !bytes.Equal(expected, canon) {
		return w, invalidBundle()
	}
	if w.Ref != "refs/ato/bundle-export/"+string(contract.SHA256(bindingDoc)) {
		return w, invalidBundle()
	}
	for _, commit := range append(slices.Clone(w.Parents), w.Commits...) {
		if len(commit) != len(w.Base) || !contract.ValidOID(ports.GitOID(commit)) {
			return w, invalidBundle()
		}
	}
	return w, nil
}

type Bundles struct {
	Directory       string
	LegacyDirectory string
	Locks           ports.HostLocks
}

var _ ports.BundleStorage = Bundles{}

func (s Bundles) lock(ctx context.Context, id ports.SHA256) (ports.FileLease, error) {
	if !contract.ValidSHA(id) || !filepath.IsAbs(s.Directory) {
		return nil, invalidBundle()
	}
	if err := os.MkdirAll(s.Directory, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(s.Directory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, invalidBundle()
	}
	real, err := filepath.EvalSymlinks(s.Directory)
	if err != nil || real != s.Directory {
		return nil, invalidBundle()
	}
	return s.Locks.Acquire(ctx, s.path(id, ".lock"), true)
}

func (s Bundles) path(id ports.SHA256, suffix string) string {
	return filepath.Join(s.Directory, string(id)+suffix)
}

// storedBundle reuses the historical archive when it already owns the
// requested identity. Newly introduced identities stay in the Go archive.
func (s Bundles) storedBundle(id ports.SHA256) (Bundles, string, error) {
	if !contract.ValidSHA(id) || s.LegacyDirectory == "" {
		return s, ".incoming", nil
	}
	find := func(dir string, suffixes ...string) (bool, error) {
		found := false
		for _, suffix := range suffixes {
			path := filepath.Join(dir, string(id)+suffix)
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return false, err
			}
			if !info.Mode().IsRegular() {
				return false, invalidBundle()
			}
			found = true
		}
		return found, nil
	}
	if modern, err := find(s.Directory, ".json", ".bundle", ".published.json", ".incoming"); modern || err != nil {
		return s, ".incoming", err
	}
	if historical, err := find(s.LegacyDirectory, ".json", ".bundle", ".published.json", ".partial"); historical || err != nil {
		s.Directory = s.LegacyDirectory
		return s, ".partial", err
	}
	return s, ".incoming", nil
}

func (s Bundles) ExportBundle(ctx context.Context, repo ports.Repository, m ports.BundleManifest) (ports.BundleManifest, error) {
	b := bindingWire(m.Binding)
	if !validBinding(b) || !contract.ValidOID(m.Commit) || !contract.ValidOID(m.Base) || !contract.ValidOID(m.Tree) {
		return m, invalidBundle()
	}
	var witness any = b
	if p, ok := ctx.Value(bundleScopeKey{}).(ports.ParentSnapshot); ok {
		witness = legacyBundleBinding{b.Parent, p.Definition.Digest, p.Task.Repository.Alias, b.Child, b.Task, b.Generation, b.Run, b.Input, b.Product}
	}
	binding, err := canonicalStruct(witness)
	if err != nil {
		return m, err
	}
	bindingID := contract.SHA256(binding)
	ref := "refs/ato/bundle-export/" + string(bindingID)
	lease, err := s.lock(ctx, bindingID)
	if err != nil {
		return m, err
	}
	defer lease.Release()
	if err = verifyRepository(ctx, repo); err != nil {
		return m, err
	}
	index := s.path(bindingID, ".export.json")
	old, err := os.ReadFile(index)
	if err == nil {
		var retained ports.BundleManifest
		if json.Unmarshal(old, &retained) != nil || !sameBinding(bindingWire(retained.Binding), b) ||
			retained.Commit != m.Commit || retained.Tree != m.Tree || retained.Base != m.Base || retained.Ref != ref {
			return m, contract.Error(ports.ErrProductChanged, nil)
		}
		checked, err := s.CheckBundle(ctx, repo, retained, true)
		if err != nil {
			return m, err
		}
		if !checked.Published {
			return m, invalidBundle()
		}
		return retained, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return m, err
	}
	parents, commits, err := graph(ctx, repo.Root, m.Base, m.Commit, m.Tree)
	if err != nil {
		return m, err
	}
	if err = publishRef(ctx, repo.Root, ref, m.Commit); err != nil {
		return m, err
	}
	var data []byte
	if m.Commit != m.Base {
		data, err = bundleGit(ctx, repo.Root, nil, MaxBundleBytes, "bundle", "create", "-", ref, "^"+string(m.Base))
		if err != nil {
			return m, err
		}
	}
	w := bundleWire{bundleFormat, b, m.Commit, m.Tree, m.Base, parents, commits, int64(len(data)), contract.SHA256(data), ref}
	doc, err := contract.Encode(map[string]any{"format": w.Format, "binding": binding, "commit": w.Commit, "tree": w.Tree,
		"initial_base": w.Base, "parents": w.Parents, "commits": w.Commits, "bytes": w.Length, "sha256": w.SHA, "ref": w.Ref})
	if err != nil {
		return m, err
	}
	m.Ref, m.Bytes, m.Digest, m.Document, m.ID = ref, w.Length, w.SHA, doc, contract.SHA256(doc)
	if _, err = parseBundle(m); err != nil {
		return m, err
	}
	if err = atomicFile(s.path(m.ID, ".bundle"), data); err != nil {
		return m, err
	}
	if err = atomicFile(s.path(m.ID, ".json"), doc); err != nil {
		return m, err
	}
	retained, err := canonicalStruct(m)
	if err != nil {
		return m, err
	}
	return m, atomicFile(index, retained)
}

func (s Bundles) ReadBundle(ctx context.Context, m ports.BundleManifest, offset int64) (ports.BundleChunk, error) {
	var out ports.BundleChunk
	if _, err := parseBundle(m); err != nil || offset < 0 || offset > m.Bytes {
		return out, invalidBundle()
	}
	stored, _, err := s.storedBundle(m.ID)
	if err != nil {
		return out, err
	}
	s = stored
	l, err := s.lock(ctx, m.ID)
	if err != nil {
		return out, err
	}
	defer l.Release()
	raw, err := os.ReadFile(s.path(m.ID, ".json"))
	if err != nil || contract.SHA256(raw) != m.ID {
		return out, invalidBundle()
	}
	f, err := os.Open(s.path(m.ID, ".bundle"))
	if err != nil {
		return out, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != m.Bytes {
		return out, invalidBundle()
	}
	out.Offset = offset
	out.Data = make([]byte, min(int64(BundleChunkBytes), m.Bytes-offset))
	if len(out.Data) > 0 {
		if _, err = f.ReadAt(out.Data, offset); err != nil {
			return out, err
		}
	}
	out.Digest = contract.SHA256(out.Data)
	next := offset + int64(len(out.Data))
	if next < m.Bytes {
		out.NextOffset = &next
	}
	return out, nil
}

func (s Bundles) ReceiveBundle(ctx context.Context, m ports.BundleManifest, ch ports.BundleChunk) (ports.BundleStatus, error) {
	var out ports.BundleStatus
	if _, err := parseBundle(m); err != nil {
		return out, invalidBundle()
	}
	if err := validateBundleChunk(m.Bytes, ch); err != nil {
		return out, err
	}
	stored, incoming, err := s.storedBundle(m.ID)
	if err != nil {
		return out, err
	}
	s = stored
	l, err := s.lock(ctx, m.ID)
	if err != nil {
		return out, err
	}
	defer l.Release()
	if known, err := s.publishedMarker(m); err != nil || known {
		return ports.BundleStatus{Published: known}, err
	}
	return receiveBundleChunk(s.path(m.ID, incoming), m.Bytes, ch)
}

func validateBundleChunk(size int64, ch ports.BundleChunk) error {
	if ch.Offset < 0 || ch.Offset > size || len(ch.Data) > BundleChunkBytes ||
		int64(len(ch.Data)) > size-ch.Offset || contract.SHA256(ch.Data) != ch.Digest {
		return invalidBundle()
	}
	end := ch.Offset + int64(len(ch.Data))
	if end < size && (len(ch.Data) == 0 || ch.NextOffset == nil || *ch.NextOffset != end) ||
		end == size && ch.NextOffset != nil {
		return invalidBundle()
	}
	return nil
}

func receiveBundleChunk(path string, size int64, ch ports.BundleChunk) (ports.BundleStatus, error) {
	var out ports.BundleStatus
	end := ch.Offset + int64(len(ch.Data))
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return out, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < ch.Offset || info.Size() > size {
		return out, invalidBundle()
	}
	overlap := min(info.Size()-ch.Offset, int64(len(ch.Data)))
	retained := info.Size()
	if overlap > 0 {
		old := make([]byte, overlap)
		if _, err = f.ReadAt(old, ch.Offset); err != nil {
			return out, err
		}
		if !bytes.Equal(old, ch.Data[:overlap]) {
			if ch.Offset != 0 {
				return out, invalidBundle()
			}
			// Only the initial verified chunk can restart a corrupt import.
			// A matching replay still preserves any staged suffix.
			if err = f.Truncate(0); err != nil {
				return out, err
			}
			overlap, retained = 0, 0
		}
	}
	if overlap < int64(len(ch.Data)) {
		if _, err = f.WriteAt(ch.Data[overlap:], ch.Offset+overlap); err != nil {
			return out, err
		}
	}
	if err = f.Sync(); err != nil {
		return out, err
	}
	next := max(end, retained)
	out.NextOffset = &next
	return out, nil
}

func (s Bundles) publishedMarker(m ports.BundleManifest) (bool, error) {
	doc, err := os.ReadFile(s.path(m.ID, ".published.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if contract.SHA256(doc) != m.ID {
		return false, invalidBundle()
	}
	return true, nil
}

func (s Bundles) CheckBundle(ctx context.Context, repo ports.Repository, m ports.BundleManifest, source bool) (ports.BundleStatus, error) {
	var out ports.BundleStatus
	w, err := parseBundle(m)
	if err != nil {
		return out, err
	}
	stored, incoming, err := s.storedBundle(m.ID)
	if err != nil {
		return out, err
	}
	s = stored
	l, err := s.lock(ctx, m.ID)
	if err != nil {
		return out, err
	}
	defer l.Release()
	if source {
		raw, err := os.ReadFile(s.path(m.ID, ".json"))
		if err != nil || contract.SHA256(raw) != m.ID {
			return out, invalidBundle()
		}
		f, err := os.Open(s.path(m.ID, ".bundle"))
		if err != nil {
			return out, err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, MaxBundleBytes+1))
		if err != nil || int64(len(data)) != m.Bytes || contract.SHA256(data) != m.Digest {
			return out, invalidBundle()
		}
		if err = verifyRepository(ctx, repo); err != nil {
			return out, err
		}
		if err = checkBundleRef(ctx, repo, m, w.Ref); err != nil {
			return out, err
		}
		return ports.BundleStatus{Published: true}, nil
	}
	published, err := s.publishedMarker(m)
	if err != nil {
		return out, err
	}
	if published {
		if err = verifyRepository(ctx, repo); err != nil {
			return out, err
		}
		ref := "refs/ato/workflow-imports/" + string(m.ID)
		if err := checkBundleRef(ctx, repo, m, ref); err != nil {
			return out, err
		}
		return ports.BundleStatus{Published: true}, nil
	}
	var offset int64
	info, err := os.Lstat(s.path(m.ID, incoming))
	if err == nil {
		if !info.Mode().IsRegular() || info.Size() > m.Bytes {
			return out, invalidBundle()
		}
		offset = info.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return out, err
	}
	out.NextOffset = &offset
	return out, nil
}

func checkBundleRef(ctx context.Context, repo ports.Repository, m ports.BundleManifest, ref string) error {
	tip, err := bundleGitText(ctx, repo.Root, "show-ref", "--verify", "--hash", ref)
	if err != nil || tip != string(m.Commit) {
		return invalidBundle()
	}
	tree, err := bundleGitText(ctx, repo.Root, "rev-parse", "--verify", ref+"^{tree}")
	if err != nil || tree != string(m.Tree) {
		return invalidBundle()
	}
	return nil
}

func (s Bundles) PublishBundle(ctx context.Context, repo ports.Repository, m ports.BundleManifest) (ports.BundleStatus, error) {
	var out ports.BundleStatus
	w, err := parseBundle(m)
	if err != nil {
		return out, err
	}
	stored, incoming, err := s.storedBundle(m.ID)
	if err != nil {
		return out, err
	}
	s = stored
	l, err := s.lock(ctx, m.ID)
	if err != nil {
		return out, err
	}
	defer l.Release()
	if err = verifyRepository(ctx, repo); err != nil {
		return out, err
	}
	ref := "refs/ato/workflow-imports/" + string(m.ID)
	if known, err := s.publishedMarker(m); err != nil || known {
		if err != nil {
			return out, err
		}
		tip, err := bundleGitText(ctx, repo.Root, "show-ref", "--verify", "--hash", ref)
		if err != nil || tip != string(m.Commit) {
			return out, invalidBundle()
		}
		return ports.BundleStatus{Published: true}, nil
	}
	path := s.path(m.ID, incoming)
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != m.Bytes {
		f.Close()
		return out, invalidBundle()
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxBundleBytes+1))
	f.Close()
	if err != nil || int64(len(data)) != m.Bytes || contract.SHA256(data) != m.Digest {
		if err == nil {
			_ = os.Remove(path)
		}
		return out, invalidBundle()
	}
	if m.Commit == m.Base {
		parents, commits, err := graph(ctx, repo.Root, m.Base, m.Commit, m.Tree)
		if err != nil || !slices.Equal(parents, w.Parents) || !slices.Equal(commits, w.Commits) {
			return out, invalidBundle()
		}
	} else if err = s.importGit(ctx, repo, m, w, data, path); err != nil {
		if errorCode(err) == ports.ErrInvalidEvidence && ctx.Err() == nil {
			if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return out, errors.Join(err, removeErr)
			}
		}
		return out, err
	}
	if err = publishImport(ctx, repo, ref, m.Commit); err != nil {
		return out, err
	}
	document, err := contract.CanonicalJSON(m.Document)
	if err != nil {
		return out, err
	}
	if err = atomicFile(s.path(m.ID, ".published.json"), document); err != nil {
		return out, err
	}
	if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return out, err
	}
	return ports.BundleStatus{Published: true}, nil
}

type bundleScopeKey struct{}

func withBundleScope(ctx context.Context, p ports.ParentSnapshot) context.Context {
	return context.WithValue(ctx, bundleScopeKey{}, p)
}

func atomicFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".atomic-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func graph(ctx context.Context, root string, base, commit, tree ports.GitOID) ([]string, []string, error) {
	head, err := bundleGitText(ctx, root, "rev-parse", "--verify", string(commit)+"^{tree}")
	if err != nil || head != string(tree) {
		return nil, nil, invalidBundle()
	}
	if _, err = bundleGitText(ctx, root, "merge-base", "--is-ancestor", string(base), string(commit)); err != nil {
		return nil, nil, invalidBundle()
	}
	line, err := bundleGitText(ctx, root, "rev-list", "--parents", "-n", "1", string(commit))
	fields := strings.Fields(line)
	if err != nil || len(fields) == 0 || fields[0] != string(commit) {
		return nil, nil, invalidBundle()
	}
	history, err := bundleGitText(ctx, root, "rev-list", fmt.Sprintf("--max-count=%d", maxCommits+1), string(commit), "^"+string(base))
	if err != nil {
		return nil, nil, err
	}
	commits := strings.Fields(history)
	if len(commits) > maxCommits {
		return nil, nil, contract.Error(ports.ErrArtifactTooLarge, nil)
	}
	slices.Sort(commits)
	if err = verifyObjectSizes(ctx, root, base, commit); err != nil {
		return nil, nil, err
	}
	return append([]string{}, fields[1:]...), append([]string{}, commits...), nil
}
