package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const MaxSpecBytes = 1 << 20
const MaxParentBytes = 4 * MaxSpecBytes

// Codec uses host Git through the frozen process port. Repository must already
// be selected by the application. ATOHome excludes the runtime's own tree.
type Codec struct {
	Exec    ports.Exec
	ATOHome string
	GitPath string
}

var _ ports.ContractCodec = Codec{}

const invalidSpec = ports.ErrInvalidSpec

func hasFields(obj object, required, optional []string) bool {
	if obj == nil {
		return false
	}
	for _, key := range required {
		if _, ok := obj[key]; !ok {
			return false
		}
	}
	for key := range obj {
		if !slices.Contains(required, key) && !slices.Contains(optional, key) {
			return false
		}
	}
	return true
}

func whitespace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

func boundedText(v any, max int) (string, bool) {
	s, ok := v.(string)
	return s, ok && len(s) <= max && !strings.ContainsRune(s, 0) && strings.TrimFunc(s, whitespace) != ""
}

func relativePath(v any) (string, bool) {
	s, ok := boundedText(v, 1024)
	if !ok || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "-") || strings.Contains(s, `\`) {
		return "", false
	}
	for _, p := range strings.Split(s, "/") {
		if p == "" || p == "." || p == ".." {
			return "", false
		}
	}
	return s, true
}

func integer(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case int:
		return int64(n), true
	case int64:
		return n, true
	default:
		return 0, false
	}
}

func isInteger(v any) bool {
	switch n := v.(type) {
	case json.Number:
		return integerLiteral(string(n))
	case int, int64:
		return true
	default:
		return false
	}
}

func versionOne(v any) bool {
	n, ok := integer(v)
	return ok && n == 1
}

func inRange(v any, low, high int64) (int64, bool) {
	n, ok := integer(v)
	return n, ok && n >= low && n <= high
}

func fallback(obj object, key string, value any) any {
	if got, ok := obj[key]; ok {
		return got
	}
	return value
}

func isTrue(v any) bool {
	switch a := v.(type) {
	case nil:
		return false
	case bool:
		return a
	case string:
		return a != ""
	case object:
		return len(a) != 0
	case []any:
		return len(a) != 0
	case []string:
		return len(a) != 0
	case json.Number:
		return a != "0"
	case float64:
		return a != 0
	default:
		return true
	}
}

func textList(v any, limit int, check func(string) bool, unique bool) ([]string, bool) {
	items, ok := v.([]any)
	if !ok || len(items) > limit {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok || !check(s) || unique && slices.Contains(out, s) {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

var taskRequired = []string{"schema_version", "repo", "base_ref", "worker_contract"}

func readSpecSource(source ports.SpecSource) (object, error) {
	if len(source.RawSpec) > MaxSpecBytes && source.RepoAlias == "" {
		return nil, Error(invalidSpec, nil)
	}
	raw, err := parseObject(source.RawSpec, ports.ErrInvalidJSON)
	if err != nil {
		return nil, err
	}
	if source.RepoAlias != "" {
		if raw["repo"] != string(source.RepoAlias) {
			return nil, Error(ports.ErrInvalidRepo, nil)
		}
		data, err := Encode(raw)
		if err != nil || len(data) > MaxSpecBytes {
			return nil, Error(invalidSpec, nil)
		}
	}
	return raw, nil
}

func (c Codec) NormalizeTask(ctx context.Context, request ports.SpecNormalization) (ports.FrozenSpec, error) {
	raw, err := readSpecSource(request.Source)
	if err != nil {
		return ports.FrozenSpec{}, err
	}
	if request.Historical {
		raw = legacyDefaults(raw)
	}
	spec, err := c.normalizeTask(ctx, request, raw)
	if err == nil && hasParentCoverage(spec.Contract.Acceptance) {
		return ports.FrozenSpec{}, ErrorDetail(invalidSpec, nil, "covers_parent is only valid in a child worker contract.")
	}
	if err == nil && hasFinalOnlyCriterion(spec.Contract.Acceptance) {
		return ports.FrozenSpec{}, ErrorDetail(invalidSpec, nil, "final_only is only valid in a parent worker contract.")
	}
	return spec, err
}

func (c Codec) normalizeTask(ctx context.Context, request ports.SpecNormalization, raw object) (ports.FrozenSpec, error) {
	blank := ports.FrozenSpec{}
	if !isInteger(raw["schema_version"]) {
		return blank, Error(invalidSpec, nil)
	}
	if !versionOne(raw["schema_version"]) {
		return blank, Error(ports.ErrUnsupportedVersion, nil)
	}
	if !hasFields(raw, taskRequired, []string{"reviewer", "worktree", "guardrails", "check_files"}) {
		return blank, Error(invalidSpec, nil)
	}
	source := request.Source
	declared, protect := raw["check_files"]
	if protect && source.Node != nil {
		return blank, ErrorDetail(ports.ErrUnsupportedCapability, nil, "check_files requires local execution without delegated checks.")
	}
	repo := request.Repository
	specRepo, ok := boundedText(raw["repo"], 4096)
	if !ok {
		return blank, Error(invalidSpec, nil)
	}
	selected := source.LocalRepoPath
	if selected == "" {
		selected = repo.Root
	}
	bound, err := c.ResolveRepository(ctx, selected)
	if err != nil {
		return blank, err
	}
	if repo.Root != "" && repo.Root != bound.Root || repo.Key != "" && repo.Key != bound.Key {
		return blank, Error(ports.ErrBindingChanged, nil)
	}
	if source.RepoAlias == "" {
		dir := source.SpecDirectory
		if dir == "" {
			dir = selected
		}
		if !filepath.IsAbs(specRepo) {
			specRepo = dir + string(os.PathSeparator) + specRepo
		}
		declared, err := c.ResolveRepository(ctx, specRepo)
		if err != nil || declared.Root != bound.Root || declared.Key != bound.Key {
			return blank, Error(ports.ErrInvalidRepo, nil)
		}
	} else if raw["repo"] != string(source.RepoAlias) || repo.Alias != "" && source.RepoAlias != repo.Alias {
		return blank, Error(ports.ErrInvalidRepo, nil)
	}
	bound.Alias = source.RepoAlias
	if bound.Alias == "" {
		bound.Alias = repo.Alias
	}
	selector, ok := boundedText(raw["base_ref"], 255)
	if !ok || strings.HasPrefix(selector, "-") || strings.IndexFunc(selector, invalidBaseCharacter) >= 0 {
		return blank, Error(invalidSpec, nil)
	}
	if source.Node != nil && !validNodeBase(selector) {
		return blank, Error(invalidSpec, nil)
	}
	baseBytes, gitErr := c.git(ctx, bound.Root, 4096, "rev-parse", "--verify", "--end-of-options", selector+"^{commit}")
	base := ports.GitOID(strings.TrimSpace(string(baseBytes)))
	if source.Node != nil && (gitErr != nil || !ValidOID(base) || ValidOID(ports.GitOID(selector)) && string(base) != selector) {
		return blank, Error(ports.ErrBaseCommitUnavailable, nil)
	}
	if gitErr != nil || !ValidOID(base) {
		return blank, Error(invalidSpec, nil)
	}
	treeBytes, gitErr := c.git(ctx, bound.Root, 4096, "rev-parse", "--verify", "--end-of-options", string(base)+"^{tree}")
	tree := ports.GitOID(strings.TrimSpace(string(treeBytes)))
	if gitErr != nil || !ValidOID(tree) {
		return blank, Error(invalidSpec, nil)
	}
	spec, err := freezeTask(raw, bound, base, tree, false, request.Historical, func(path string) (ports.SHA256, error) {
		oid, err := c.git(ctx, bound.Root, 4096, "rev-parse", "--verify", "--end-of-options", string(base)+":"+path)
		if err != nil || !ValidOID(ports.GitOID(strings.TrimSpace(string(oid)))) {
			return "", Error(invalidSpec, nil)
		}
		data, err := c.git(ctx, bound.Root, MaxSpecBytes+1, "cat-file", "blob", strings.TrimSpace(string(oid)))
		if err != nil || len(data) > MaxSpecBytes {
			return "", Error(invalidSpec, nil)
		}
		return SHA256(data), nil
	})
	if err != nil || !protect {
		return spec, err
	}
	manifest, err := c.freezeCheckFiles(ctx, spec, declared)
	if err != nil {
		return blank, err
	}
	doc, err := parseObject(spec.Document, ports.ErrStateCorrupt)
	if err != nil {
		return blank, err
	}
	doc["frozen_check_files"] = manifest
	spec.Document, err = Encode(doc)
	if err != nil || len(spec.Document) > MaxSpecBytes {
		return blank, Error(invalidSpec, nil)
	}
	return ReadFrozenTask(spec.Document, SHA256(spec.Document), bound, tree)
}

// ResolveNodeSource pins a literal selector before normalization. The resolver
// can leave it unchanged to use the local repository (including offline nodes).
func ResolveNodeSource(source ports.SpecSource, resolve func(string) ports.GitOID) (ports.SpecSource, error) {
	raw, err := readSpecSource(source)
	if err != nil {
		return source, err
	}
	selector, ok := raw["base_ref"].(string)
	if !ok || !validNodeBase(selector) {
		return source, Error(invalidSpec, nil)
	}
	if oid := resolve(selector); oid != "" && string(oid) != selector {
		raw["base_ref"] = string(oid)
		source.RawSpec, err = Encode(raw)
	}
	return source, err
}

func validNodeBase(ref string) bool {
	if ref == "" || len(ref) > 255 || ref == "@" || strings.HasPrefix(ref, "-") || strings.HasSuffix(ref, ".") ||
		strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.ContainsAny(ref, "~^:?*[") ||
		strings.IndexFunc(ref, invalidBaseCharacter) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func invalidBaseCharacter(r rune) bool {
	return whitespace(r) || r < 32 || r == 127 || strings.ContainsRune("$`\\;&|<>()", r)
}

func (c Codec) git(ctx context.Context, root string, limit int64, args ...string) ([]byte, error) {
	if c.Exec == nil {
		return nil, Error(ports.ErrInternal, nil)
	}
	git := c.GitPath
	if git == "" {
		git = "/usr/bin/git"
	}
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	env := []string{"PATH=/bin:/usr/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ALLOW_PROTOCOL="}
	argv := []string{git, "--git-dir=" + filepath.Join(root, ".git"), "-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.fsmonitor=false", "-c", "submodule.recurse=false", "-c", "protocol.allow=never"}
	// Address Git metadata directly so neither the process gate nor Git needs
	// to reconstruct a working directory on a mounted volume.
	out, err := c.Exec.Run(wait, ports.ExecRequest{
		Role: ports.ProcessProbe, Argv: append(argv, args...),
		Directory: "/", Env: env, MaxOutputBytes: limit, NewSession: true,
	}, ports.ExecHooks{})
	if err != nil || out.Truncated || out.ExitCode == nil || *out.ExitCode != 0 {
		return nil, Error(invalidSpec, nil)
	}
	return out.Stdout, nil
}

func realPath(path string) (string, error) {
	path, err := absolutePath(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func absolutePath(path string) (string, error) {
	if path == "" {
		return "", Error(ports.ErrInvalidRepo, nil)
	}
	if strings.HasPrefix(path, "~") {
		first, rest, _ := strings.Cut(path[1:], "/")
		var home string
		var err error
		if first == "" {
			home, err = os.UserHomeDir()
		} else {
			var account *user.User
			account, err = user.Lookup(first)
			if err == nil {
				home = account.HomeDir
			}
		}
		if err != nil {
			return "", err
		}
		path = home
		if rest != "" {
			path += string(os.PathSeparator) + rest
		}
	}
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = wd + string(os.PathSeparator) + path
	}
	return path, nil
}

func resolveMissingPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil || !os.IsNotExist(err) {
		return resolved, err
	}
	dir := filepath.Dir(path)
	if dir == path {
		return "", err
	}
	parent, err := resolveMissingPath(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func inside(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// ResolveRepository returns the primary worktree and Git common directory.
// Authorized journal operations can use this binding before spec normalization.
func (c Codec) ResolveRepository(ctx context.Context, selected string) (ports.Repository, error) {
	bad := Error(ports.ErrInvalidRepo, nil)
	root, err := realPath(selected)
	if err != nil {
		return ports.Repository{}, bad
	}
	data, err := c.git(ctx, root, 1<<16, "rev-parse", "--path-format=absolute", "--is-bare-repository", "--git-common-dir")
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if err != nil || len(lines) != 2 || lines[0] != "false" {
		return ports.Repository{}, bad
	}
	common, err := realPath(lines[1])
	if err != nil {
		return ports.Repository{}, bad
	}
	worktrees, err := c.git(ctx, root, 1<<20, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return ports.Repository{}, bad
	}
	// A .git file alone is insufficient authority. Require the selected path
	// to appear in Git's own worktree inventory before binding its primary.
	var primary string
	var registered bool
	for _, record := range strings.Split(string(worktrees), "\x00\x00") {
		first, _, _ := strings.Cut(record, "\x00")
		path, ok := strings.CutPrefix(first, "worktree ")
		if !ok {
			continue
		}
		if primary == "" {
			primary = path
		}
		if filepath.Clean(path) == root {
			registered = true
			break
		}
	}
	if !registered {
		return ports.Repository{}, bad
	}
	root, err = realPath(primary)
	if err != nil {
		return ports.Repository{}, bad
	}
	atoHome := c.ATOHome
	if atoHome == "" {
		atoHome = os.Getenv("ATO_HOME")
	}
	if atoHome == "" {
		atoHome = "~/.local/share/ato"
	}
	home, err := absolutePath(atoHome)
	if err != nil {
		return ports.Repository{}, bad
	}
	home, err = resolveMissingPath(home)
	if err != nil || inside(home, root) || inside(root, home) {
		return ports.Repository{}, bad
	}
	return ports.Repository{Root: root, Key: ports.RepoKey(common)}, nil
}

func legacyDefaults(raw object) object {
	out := maps.Clone(raw)
	if worker, ok := raw["worker_contract"].(object); ok {
		copy := maps.Clone(worker)
		copy["timeout_seconds"] = fallback(worker, "timeout_seconds", 600)
		out["worker_contract"] = copy
	}
	if reviewer, ok := raw["reviewer"].(object); ok {
		copy := maps.Clone(reviewer)
		if members, list := reviewer["members"].([]any); list {
			newMembers := slices.Clone(members)
			for i, member := range members {
				if m, ok := member.(object); ok {
					copyMember := maps.Clone(m)
					copyMember["timeout_seconds"] = fallback(m, "timeout_seconds", 300)
					newMembers[i] = copyMember
				}
			}
			copy["members"] = newMembers
		} else if _, panel := reviewer["members"]; !panel {
			copy["timeout_seconds"] = fallback(reviewer, "timeout_seconds", 300)
		}
		out["reviewer"] = copy
	}
	return out
}

func freezeTask(raw object, repo ports.Repository, base, tree ports.GitOID, stored, historical bool,
	blob func(string) (ports.SHA256, error)) (ports.FrozenSpec, error) {
	blank := ports.FrozenSpec{}
	worker, workerDoc, err := normalizeWorker(raw["worker_contract"], stored)
	if err != nil {
		return blank, err
	}
	reviewer, reviewerDoc, err := normalizeReviewer(raw["reviewer"], stored, blob)
	if err != nil {
		return blank, err
	}
	worktree := raw["worktree"]
	if !isTrue(worktree) {
		worktree = object{}
	}
	wt, _ := worktree.(object)
	if !hasFields(wt, nil, []string{"shared_env_links"}) {
		return blank, Error(invalidSpec, nil)
	}
	links, ok := textList(fallback(wt, "shared_env_links", []any{}), 3, func(s string) bool {
		return s == ".venv" || s == "venv" || s == "node_modules"
	}, true)
	if !ok {
		return blank, Error(invalidSpec, nil)
	}
	doc := object{"schema_version": 1, "repo": repo.Root, "repo_key": repo.Key, "base_ref": base,
		"worker_contract": workerDoc, "reviewer": nil, "worktree": object{"shared_env_links": links}}
	if reviewer != nil {
		doc["reviewer"] = reviewerDoc
	}
	var guard ports.Guardrails
	if raw["guardrails"] != nil {
		g, gd, err := normalizeGuardrails(raw["guardrails"])
		if err != nil {
			return blank, err
		}
		guard, doc["guardrails"] = g, gd
	}
	var checkFiles *ports.FrozenCheckFiles
	if manifest, present := raw["frozen_check_files"]; stored && present {
		checkFiles, err = readCheckFiles(manifest)
		if err != nil {
			return blank, err
		}
		doc["frozen_check_files"] = manifest
	}
	canonical, err := Encode(doc)
	limit := MaxSpecBytes
	if stored {
		limit = MaxParentBytes
	}
	if err != nil || len(canonical) > limit {
		return blank, Error(invalidSpec, nil)
	}
	legacy := historical || worker.LegacyTimeoutSeconds != nil
	if reviewer != nil {
		legacy = legacy || reviewer.LegacyTimeoutSeconds != nil || slices.ContainsFunc(reviewer.Members, func(m ports.ReviewMemberConfig) bool {
			return m.LegacyTimeoutSeconds != nil
		})
	}
	return ports.FrozenSpec{Document: canonical, Digest: SHA256(canonical), Repo: repo, Base: base,
		BaseTree: tree, Contract: worker, Reviewer: reviewer, Guardrails: guard, CheckFiles: checkFiles, SharedEnvironmentLinks: links, Legacy: legacy}, nil
}

// ReadFrozenTask validates a stored spec against its authoritative digest.
// Exact stored bytes are retained after the typed view and digest are checked.
func ReadFrozenTask(data ports.JSONDocument, expected ports.SHA256, repo ports.Repository, tree ports.GitOID) (ports.FrozenSpec, error) {
	bad := Error(ports.ErrStateCorrupt, nil)
	raw, err := parseObject(data, ports.ErrStateCorrupt)
	if err != nil {
		return ports.FrozenSpec{}, err
	}
	version, ok := integer(raw["schema_version"])
	if !ok || version != 1 {
		return ports.FrozenSpec{}, Error(ports.ErrUnsupportedVersion, nil)
	}
	if !hasFields(raw, []string{"schema_version", "repo", "repo_key", "base_ref", "worker_contract", "reviewer", "worktree"}, []string{"guardrails", "frozen_check_files"}) {
		return ports.FrozenSpec{}, bad
	}
	root, rootOK := raw["repo"].(string)
	key, keyOK := raw["repo_key"].(string)
	if !rootOK || !keyOK || root == "" || key == "" {
		return ports.FrozenSpec{}, bad
	}
	if repo.Root != "" && repo.Root != root || repo.Key != "" && string(repo.Key) != key {
		return ports.FrozenSpec{}, Error(ports.ErrBindingChanged, nil)
	}
	repo.Root, repo.Key = root, ports.RepoKey(key)
	base, _ := raw["base_ref"].(string)
	if !ValidOID(ports.GitOID(base)) || tree != "" && !ValidOID(tree) || !ValidSHA(expected) {
		return ports.FrozenSpec{}, bad
	}
	frozen, err := freezeTask(raw, repo, ports.GitOID(base), tree, true, false, nil)
	canonical, encodingErr := Encode(raw)
	if err != nil || encodingErr != nil || frozen.Digest != expected || !bytes.Equal(frozen.Document, canonical) {
		return ports.FrozenSpec{}, bad
	}
	frozen.Document = bytes.Clone(data)
	return frozen, nil
}

func validChars(s string, minChars, maxChars int) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0) &&
		utf8.RuneCountInString(s) >= minChars && utf8.RuneCountInString(s) <= maxChars
}

// ReplayTask reproduces the historical normalizer only when the authority's
// frozen preview predates observer-only execution. The original digest and
// document must agree before a node can use the reconstructed contract.
func (c Codec) ReplayTask(ctx context.Context, request ports.SpecNormalization, stored ports.JSONDocument, digest ports.SHA256) (ports.FrozenSpec, error) {
	original, err := CanonicalJSON(stored)
	if err != nil || SHA256(original) != digest {
		return ports.FrozenSpec{}, Error(ports.ErrBindingChanged, nil)
	}
	spec, err := c.NormalizeTask(ctx, request)
	if err != nil {
		return ports.FrozenSpec{}, err
	}
	if spec.Digest != digest || !bytes.Equal(spec.Document, original) {
		return ports.FrozenSpec{}, Error(ports.ErrBindingChanged, nil)
	}
	spec.Document = bytes.Clone(stored)
	return spec, nil
}

// ValidationPreview mirrors the standalone source shape. Legacy timeout
// values and their source are display metadata under observer-only execution.
func ValidationPreview(spec ports.FrozenSpec, request ports.SpecNormalization) (ports.JSONDocument, error) {
	raw, err := parseObject(request.Source.RawSpec, ports.ErrInvalidJSON)
	if err != nil {
		return nil, err
	}
	workerSource, reviewerSource, memberSources := normalizedTimeoutSources(spec, raw, request.Historical)
	repo := spec.Repo.Root
	if request.Source.RepoAlias != "" {
		repo = string(request.Source.RepoAlias)
	}
	preview := object{"repo": repo, "base_commit": spec.Base, "spec_sha256": spec.Digest, "valid": true,
		"worker_kind": spec.Contract.Agent.Kind, "sandbox": spec.Contract.Sandbox.Mode,
		"execution_policy": ports.ObserverOnly, "execution_deadline": nil,
		"timeout_seconds":      spec.Contract.LegacyTimeoutSeconds,
		"timeout_source":       workerSource,
		"commit_on_completion": spec.Contract.CommitOnCompletion, "push_on_completion": spec.PushEnabled()}
	addCheckFilesPreview(preview, spec)
	if from := request.Source.RetryFrom; from != nil {
		retry := object{"task_id": from.Task, "run_id": from.Run}
		if from.Commit != "" {
			retry["commit"] = from.Commit
		}
		preview["retry_from"] = retry
	}
	if spec.Contract.ValidationScope != "" {
		addValidationPreview(preview, spec.Contract)
	}
	if spec.Repo.Root == "" {
		delete(preview, "repo")
		delete(preview, "base_commit")
		delete(preview, "spec_sha256")
		preview["workspace"] = true
	}
	if spec.Reviewer == nil {
		return Encode(preview)
	}
	if spec.Reviewer.LegacyTimeoutSeconds != nil {
		preview["reviewer_timeout_seconds"] = spec.Reviewer.LegacyTimeoutSeconds
		preview["reviewer_timeout_source"] = reviewerSource
	}
	if len(spec.Reviewer.Members) > 0 {
		doc, err := parseObject(spec.Reviewer.Document, ports.ErrStateCorrupt)
		if err != nil {
			return nil, err
		}
		members, _ := doc["members"].([]any)
		if len(members) != len(spec.Reviewer.Members) {
			return nil, Error(ports.ErrStateCorrupt, nil)
		}
		for i, item := range members {
			member, ok := item.(object)
			if !ok {
				return nil, Error(ports.ErrStateCorrupt, nil)
			}
			member["execution_policy"], member["execution_deadline"] = ports.ObserverOnly, nil
			if source, ok := memberSources[spec.Reviewer.Members[i].ID]; ok {
				member["timeout_source"] = source
			} else {
				member["timeout_source"] = nil
			}
		}
		doc["execution"], preview["reviewer"] = "sequential", doc
	}
	return Encode(preview)
}

// PopulateTaskTimeoutSources supplies provenance when creating a task record
// from a normalized or replayed spec. Historical replay requires the original
// normalization request. For an already frozen DAG spec use current mode.
// When reading an existing record, use the provenance from storage.
func PopulateTaskTimeoutSources(record *ports.TaskRecord, request ports.SpecNormalization) error {
	var raw object
	if request.Historical {
		var err error
		raw, err = parseObject(request.Source.RawSpec, ports.ErrInvalidJSON)
		if err != nil {
			return err
		}
	}
	worker, _, members := normalizedTimeoutSources(record.Spec, raw, request.Historical)
	record.LegacySpecTimeoutSource = worker
	record.LegacyReviewerSources = members
	return nil
}

func normalizedTimeoutSources(spec ports.FrozenSpec, raw object, historical bool) (worker, reviewer *string, members map[string]string) {
	rawWorker, _ := raw["worker_contract"].(object)
	worker = timeoutSource(spec.Contract.LegacyTimeoutSeconds, rawWorker, historical)
	if spec.Reviewer == nil {
		return worker, nil, nil
	}
	rawReviewer, _ := raw["reviewer"].(object)
	reviewer = timeoutSource(spec.Reviewer.LegacyTimeoutSeconds, rawReviewer, historical)
	byID := make(map[string]object)
	if historical {
		original, _ := rawReviewer["members"].([]any)
		for _, item := range original {
			member, _ := item.(object)
			id, _ := member["id"].(string)
			byID[id] = member
		}
	}
	for _, member := range spec.Reviewer.Members {
		if source := timeoutSource(member.LegacyTimeoutSeconds, byID[member.ID], historical); source != nil {
			if members == nil {
				members = make(map[string]string)
			}
			members[member.ID] = *source
		}
	}
	return worker, reviewer, members
}

func timeoutSource(timeout *int64, raw object, historical bool) *string {
	if timeout == nil {
		return nil
	}
	source := "default"
	if _, explicit := raw["timeout_seconds"]; explicit || !historical {
		source = "spec"
	}
	return &source
}
