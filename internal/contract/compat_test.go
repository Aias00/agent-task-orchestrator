package contract

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func fixture(t *testing.T, lane, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "compat", lane, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func expectedSHA(data []byte) ports.SHA256 {
	sum := sha256.Sum256(data)
	return ports.SHA256(hex.EncodeToString(sum[:]))
}

func TestCanonicalReferenceVectors(t *testing.T) {
	type vector struct {
		ID          string
		Input       string
		InputHex    string `json:"input_hex"`
		Prefix      string
		Suffix      string
		Repeat      string
		RepeatCount int    `json:"repeat_count"`
		Expected    string `json:"expected_utf8"`
		Code        ports.ErrorCode
	}
	var vectors struct {
		Canonical  []vector
		Rejected   []vector
		DigestOnly []vector `json:"digest_only"`
	}
	if err := json.Unmarshal(fixture(t, "contracts", "vectors.json"), &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors.Canonical {
		t.Run(v.ID, func(t *testing.T) {
			doc, err := (Codec{}).StrictObject([]byte(v.Input), ports.ErrInvalidJSON)
			if err != nil || string(doc) != v.Input {
				t.Fatalf("strict object = %q, %v", doc, err)
			}
			b, err := CanonicalJSON(doc)
			if err != nil || string(b) != v.Expected || SHA256(b) != expectedSHA([]byte(v.Expected)) {
				t.Fatalf("canonical = %q, %v; want %q", b, err, v.Expected)
			}
		})
	}
	for _, v := range vectors.Rejected {
		t.Run(v.ID, func(t *testing.T) {
			input := []byte(v.Input)
			if v.InputHex != "" {
				var err error
				input, err = hex.DecodeString(v.InputHex)
				if err != nil {
					t.Fatal(err)
				}
			} else if v.RepeatCount != 0 {
				input = []byte(v.Prefix + strings.Repeat(v.Repeat, v.RepeatCount) + v.Suffix)
			}
			_, err := (Codec{}).StrictObject(input, ports.ErrInvalidJSON)
			if err == nil || PublicError(err).Code != v.Code {
				t.Fatalf("error = %v; want %q", err, v.Code)
			}
		})
	}
	for _, v := range vectors.DigestOnly {
		t.Run(v.ID, func(t *testing.T) {
			digest, err := Digest(ports.JSONDocument(v.Expected))
			if err != nil || digest != expectedSHA([]byte(v.Expected)) {
				t.Fatalf("digest = %q, %v", digest, err)
			}
		})
	}
}

const fixtureBase = ports.GitOID("0000000000000000000000000000000000000001")
const fixtureTree = ports.GitOID("0000000000000000000000000000000000000002")

func TestNormalizeSpecGolden(t *testing.T) {
	input := fixture(t, "core", "spec-input.json")
	tests := []struct {
		name       string
		historical bool
		worker     *int64
	}{
		{"current", false, nil},
		{"legacy", true, ptr(int64(600))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := parseObject(input, ports.ErrInvalidJSON)
			if err != nil {
				t.Fatal(err)
			}
			if tc.historical {
				raw = legacyDefaults(raw)
			}
			repo := ports.Repository{Alias: "demo", Root: "/fixture/repo", Key: "/fixture/repository.git"}
			spec, err := freezeTask(raw, repo, fixtureBase, fixtureTree, false, tc.historical, func(path string) (ports.SHA256, error) {
				if path != "docs/规则.md" {
					t.Fatalf("unexpected blob lookup of %q", path)
				}
				return "000000000000000000000000000000000000000000000000000000000000000b", nil
			})
			if err != nil {
				t.Fatal(err)
			}
			expected := bytes.TrimSuffix(fixture(t, "core", "spec-"+tc.name+".golden.json"), []byte("\n"))
			if !bytes.Equal(spec.Document, expected) || spec.Digest != expectedSHA(expected) {
				t.Fatalf("normalized = %s, %s", spec.Document, spec.Digest)
			}
			if !same(spec.Contract.LegacyTimeoutSeconds, tc.worker) || spec.Legacy != tc.historical ||
				spec.Contract.Agent.Transport != ports.WorkerAppServer || spec.BaseTree != fixtureTree {
				t.Fatalf("bad typed contract: %#v", spec)
			}
			stored := append([]byte(" \n"), expected...)
			old, err := ReadFrozenTask(stored, spec.Digest, repo, fixtureTree)
			if err != nil || !bytes.Equal(old.Document, stored) {
				t.Fatalf("frozen reload = %s, %v", old.Document, err)
			}
			view, err := WorkerContractView(spec, ports.StandaloneTask)
			if err != nil || !bytes.Contains(view, []byte(`["fixture-check","name with spaces","--literal=$X"]`)) {
				t.Fatalf("worker view = %s, %v", view, err)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func same[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

type fixtureExec struct{ root, common string }

func (f fixtureExec) Start(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error) {
	return nil, Error(ports.ErrInternal, nil)
}

func (f fixtureExec) Run(_ context.Context, request ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
	if request.Role != ports.ProcessProbe || request.Directory != "/" || !slices.Contains(request.Argv, "--git-dir="+filepath.Join(f.root, ".git")) {
		return ports.ProcessResult{}, Error(ports.ErrInvalidRepo, nil)
	}
	var output string
	switch {
	case slices.Contains(request.Argv, "--is-bare-repository"):
		output = "false\n" + f.common + "\n"
	case slices.Contains(request.Argv, "worktree"):
		output = "worktree " + f.root + "\x00\x00"
	case slices.Contains(request.Argv, string(fixtureBase)+"^{commit}"), slices.Contains(request.Argv, "HEAD^{commit}"):
		output = string(fixtureBase) + "\n"
	case slices.Contains(request.Argv, string(fixtureBase)+"^{tree}"):
		output = string(fixtureTree) + "\n"
	case slices.Contains(request.Argv, string(fixtureBase)+":docs/规则.md"):
		output = "0000000000000000000000000000000000000003\n"
	case slices.Contains(request.Argv, "cat-file"):
		output = "synthetic design doc\n"
	default:
		return ports.ProcessResult{ExitCode: ptr(1)}, nil
	}
	return ports.ProcessResult{ExitCode: ptr(0), Stdout: []byte(output)}, nil
}

func fixtureCodec(t *testing.T) (Codec, ports.Repository) {
	t.Helper()
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(root, ".git")
	if err := os.Mkdir(common, 0700); err != nil {
		t.Fatal(err)
	}
	return Codec{Exec: fixtureExec{root, common}, ATOHome: t.TempDir()}, ports.Repository{Alias: "demo", Root: root, Key: ports.RepoKey(common)}
}

func TestReplayFrozenTask(t *testing.T) {
	c, repo := fixtureCodec(t)
	node := ports.NodeID("fixture")
	req := ports.SpecNormalization{Source: ports.SpecSource{RepoAlias: "demo", Node: &node,
		RawSpec: fixture(t, "core", "spec-input.json")}, Repository: repo, Historical: true}
	frozen, err := c.NormalizeTask(context.Background(), req)
	if err != nil || !same(frozen.Contract.LegacyTimeoutSeconds, ptr(int64(600))) {
		t.Fatalf("normalization = %#v, %v", frozen, err)
	}
	preview, err := ValidationPreview(frozen, req)
	if err != nil || !bytes.Contains(preview, []byte(`"execution_deadline":null`)) ||
		!bytes.Contains(preview, []byte(`"reviewer_timeout_source":"default"`)) {
		t.Fatalf("preview = %s, %v", preview, err)
	}
	replayed, err := c.ReplayTask(context.Background(), req, frozen.Document, frozen.Digest)
	if err != nil || replayed.Digest != frozen.Digest {
		t.Fatalf("replay = %#v, %v", replayed, err)
	}
	req.Historical = false
	_, err = c.ReplayTask(context.Background(), req, frozen.Document, frozen.Digest)
	if err == nil || PublicError(err).Code != ports.ErrBindingChanged {
		t.Fatalf("wrong replay mode accepted: %v", err)
	}
}

func TestNormalizedTaskTimeoutSources(t *testing.T) {
	c, repo := fixtureCodec(t)
	raw, err := parseObject(fixture(t, "core", "spec-input.json"), ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	raw["reviewer"] = object{"members": []object{
		{"id": "specified", "agent": object{"kind": "codex"}, "timeout_seconds": 275},
		{"id": "defaulted", "agent": object{"kind": "agy"}},
	}}
	doc, err := Encode(raw)
	if err != nil {
		t.Fatal(err)
	}
	request := ports.SpecNormalization{Source: ports.SpecSource{RepoAlias: "demo", RawSpec: doc}, Repository: repo}
	for _, historical := range []bool{false, true} {
		request.Historical = historical
		frozen, err := c.NormalizeTask(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		record := ports.TaskRecord{Spec: frozen}
		if err := PopulateTaskTimeoutSources(&record, request); err != nil {
			t.Fatal(err)
		}
		if record.LegacyReviewerSources["specified"] != "spec" || record.LegacyReviewerSourcesRaw != nil {
			t.Fatalf("reviewer sources = %#v, raw = %s", record.LegacyReviewerSources, record.LegacyReviewerSourcesRaw)
		}
		if historical {
			if !same(record.LegacySpecTimeoutSource, ptr("default")) || record.LegacyReviewerSources["defaulted"] != "default" {
				t.Fatalf("historical source projection = %#v", record)
			}
			preview, err := ValidationPreview(frozen, request)
			if err != nil || !bytes.Contains(preview, []byte(`"timeout_seconds":300,"timeout_source":"default"`)) ||
				!bytes.Contains(preview, []byte(`"execution_deadline":null`)) {
				t.Fatalf("historical preview = %s, %v", preview, err)
			}
		} else if record.LegacySpecTimeoutSource != nil || len(record.LegacyReviewerSources) != 1 {
			t.Fatalf("current source projection = %#v", record)
		}
		if record.Spec.Digest != frozen.Digest || !bytes.Equal(record.Spec.Document, frozen.Document) {
			t.Fatal("source projection changed the frozen spec")
		}
	}
}

func TestParentNormalizeAndReload(t *testing.T) {
	c, repo := fixtureCodec(t)
	worker := ports.JSONDocument(`{"objective":"fixtures","scope":"parent scope","authorization":"Read fixture","permissions":{"network_access":true},"acceptance":[{"id":"proof","kind":"manual","description":"Inspect fixture"}]}`)
	child := ports.JSONDocument(`{"objective":"child objective","scope":"child scope","authorization":"Read fixture","acceptance":[{"id":"proof","kind":"manual","description":"Inspect fixture"}]}`)
	raw, err := Encode(object{"schema_version": 1, "repo": "demo", "base_ref": fixtureBase, "max_parallel": 3, "worker_contract": worker,
		"children": []object{
			{"child_key": "first", "depends_on": []string{"start"}, "worker_contract": child},
			{"child_key": "start", "depends_on": []string{}, "worker_contract": child},
			{"child_key": "unrelated", "depends_on": []string{}, "worker_contract": child},
		}})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := c.NormalizeParent(context.Background(), ports.SpecNormalization{
		Source: ports.SpecSource{RepoAlias: "demo", RawSpec: raw}, Repository: repo})
	if err != nil {
		t.Fatal(err)
	}
	if parent.Spec.Contract.MaxAttempts != 1 || parent.Children[0].Name != "start" ||
		parent.Children[1].Name != "unrelated" || parent.Children[2].Name != "first" ||
		!isEnabled(parent.Children[2].Spec.Contract.Sandbox.NetworkAccess) ||
		parent.Children[2].Spec.Contract.Scope != "Parent objective: fixtures\nParent scope: parent scope\nChild scope: child scope" {
		t.Fatalf("invalid normalized parent: %#v", parent)
	}
	stored, err := ReadFrozenParent(parent.Document, parent.Digest, repo)
	if err != nil || len(stored.Children) != 3 || stored.Children[2].Spec.Digest != parent.Children[2].Spec.Digest {
		t.Fatalf("stored parent = %#v, %v", stored, err)
	}
}

func TestHostGitOptInIsFrozenAndStandaloneOnly(t *testing.T) {
	codec, repo := fixtureCodec(t)
	t.Setenv("ATO_HOME", codec.ATOHome)
	t.Setenv("CODEX_HOME", t.TempDir())
	source := ports.SpecSource{RepoAlias: repo.Alias, RawSpec: fixture(t, "core", "spec-input.json")}
	norm := ports.SpecNormalization{Source: source, Repository: repo}
	raw, err := parseObject(source.RawSpec, ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := codec.NormalizeTask(t.Context(), norm)
	if err != nil || legacy.Digest != expectedSHA(legacy.Document) ||
		bytes.Contains(legacy.Document, []byte(`"commit_on_completion"`)) || legacy.Contract.CommitOnCompletion {
		t.Fatalf("default changed the frozen document: %s %v", legacy.Document, err)
	}
	defaultPreview, err := ValidationPreview(legacy, norm)
	if err != nil || !bytes.Contains(defaultPreview, []byte(`"commit_on_completion":false`)) {
		t.Fatalf("wrong default preview: %s %v", defaultPreview, err)
	}
	worker := raw["worker_contract"].(object)
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"enabled", true}, {"disabled", false}, {"string", "true"}, {"number", 1}, {"null", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker["commit_on_completion"] = tc.value
			input, err := Encode(raw)
			if err != nil {
				t.Fatal(err)
			}
			testNorm := norm
			testNorm.Source.RawSpec = input
			spec, err := codec.NormalizeTask(t.Context(), testNorm)
			value, valid := tc.value.(bool)
			if !valid {
				if err == nil || PublicError(err).Code != ports.ErrInvalidSpec {
					t.Fatalf("nonboolean opt-in accepted: %v", err)
				}
				return
			}
			if err != nil || spec.Digest == legacy.Digest || spec.Contract.CommitOnCompletion != value {
				t.Fatalf("boolean opt-in was not frozen: %s %v", spec.Document, err)
			}
			doc, err := parseObject(spec.Document, ports.ErrInvalidJSON)
			if err != nil || doc["worker_contract"].(object)["commit_on_completion"] != value {
				t.Fatalf("frozen bool differs from source: %s %v", spec.Document, err)
			}
			preview, err := ValidationPreview(spec, testNorm)
			if err != nil {
				t.Fatal(err)
			}
			view, err := parseObject(preview, ports.ErrInvalidJSON)
			if err != nil || view["commit_on_completion"] != value {
				t.Fatalf("preview bool differs from frozen contract: %s %v", preview, err)
			}
		})
	}
	delete(worker, "commit_on_completion")
	for _, role := range []string{"parent_role", "child_role"} {
		t.Run(role, func(t *testing.T) {
			parentWorker, childWorker := maps.Clone(worker), maps.Clone(worker)
			if role == "parent_role" {
				parentWorker["commit_on_completion"] = true
			} else {
				childWorker["commit_on_completion"] = true
			}
			doc, err := Encode(object{
				"schema_version": 1, "repo": repo.Alias, "base_ref": fixtureBase, "max_parallel": 1,
				"worker_contract": parentWorker,
				"children":        []object{{"child_key": "child", "depends_on": []string{}, "worker_contract": childWorker}},
			})
			if err != nil {
				t.Fatal(err)
			}
			parentNorm := norm
			parentNorm.Source.RawSpec = doc
			if _, err = codec.NormalizeParent(t.Context(), parentNorm); err == nil || PublicError(err).Code != ports.ErrHostGitScopeUnsupported {
				t.Fatalf("workflow opt-in accepted for %s: %v", role, err)
			}
		})
	}
}

func TestLegacyJournalAndJSONBCompatibility(t *testing.T) {
	var vectors struct {
		Request struct {
			Operation            ports.Operation
			Arguments            string
			Root                 string
			Key                  ports.RepoKey
			CanonicalArguments   string `json:"canonical_arguments"`
			CanonicalDigestInput string `json:"canonical_digest_input"`
		}
		JSONB struct {
			Original  string
			Canonical string
			Same      string `json:"has_original_meaning"`
			Lost      string `json:"lost_negative_zero"`
		} `json:"jsonb_history"`
	}
	if err := json.Unmarshal(fixture(t, "core", "digests.json"), &vectors); err != nil {
		t.Fatal(err)
	}
	r := vectors.Request
	args, err := ValidateArguments(r.Operation, ports.JSONDocument(r.Arguments), false)
	if err != nil {
		t.Fatal(err)
	}
	doc, digest, err := LocalRequestDigest(r.Operation, args, &ports.Repository{Root: r.Root, Key: r.Key})
	if err != nil || string(doc) != r.CanonicalArguments || digest != expectedSHA([]byte(r.CanonicalDigestInput)) {
		t.Fatalf("request digest = %s, %s, %v", doc, digest, err)
	}
	old := vectors.JSONB
	expected := expectedSHA([]byte(old.Canonical))
	for _, source := range []string{old.Original, old.Same} {
		retained, err := VerifyDocument(ports.JSONDocument(source), expected)
		if err != nil || string(retained) != source {
			t.Fatalf("verify document = %q, %v", retained, err)
		}
	}
	if _, err = VerifyDocument(ports.JSONDocument(old.Lost), expected); err == nil || PublicError(err).Code != ports.ErrStateCorrupt {
		t.Fatalf("lost numeric meaning admitted: %v", err)
	}
}

func TestOperationAndReceiptBoundaries(t *testing.T) {
	id := ports.TaskID("task-00000000000000000000000000000001")
	args := ports.JSONDocument(`{"task_id":"task-00000000000000000000000000000001","command_cursor":0,"command_limit":100}`)
	doc, err := ValidateArguments(ports.OpStatus, args, true)
	if err != nil || string(doc) != `{"check_history":false,"command_cursor":0,"command_limit":100,"task_id":"task-00000000000000000000000000000001"}` {
		t.Fatalf("status arguments = %q, %v", doc, err)
	}
	if _, err := ValidateArguments(ports.OpStatus, args, false); err == nil {
		t.Fatal("accepted cluster-only paging fields in local operation")
	}
	if err := Error(ports.ErrNotFound, &id); err.TaskID != nil || ExitCode(err) != 3 || HTTPStatus(err) != 404 {
		t.Fatalf("invalid public not-found error: %#v", err)
	}
	invocations := []ports.CheckInvocation{{Argv: []string{"fixture-check", "name with spaces", "中文/<&>", "--literal=$X"}, Passed: true}}
	digest, err := CheckReceiptDigest(id, "snapshot", "passed", invocations)
	expected := `{"criterion_id":"snapshot","invocations":[{"argv":["fixture-check","name with spaces","中文/<&>","--literal=$X"],"passed":true,"returncode":0}],"state":"passed","task_id":"task-00000000000000000000000000000001"}`
	if err != nil || digest != expectedSHA([]byte(expected)) {
		t.Fatalf("receipt digest = %q, %v", digest, err)
	}
	invocations = append(invocations, ports.CheckInvocation{Argv: []string{"fixture-missing"}, ExitCode: -1})
	digest, err = CheckReceiptDigest(id, "snapshot", "failed", invocations)
	expected = `{"criterion_id":"snapshot","invocations":[{"argv":["fixture-check","name with spaces","中文/<&>","--literal=$X"],"passed":true,"returncode":0},{"argv":["fixture-missing"],"passed":false,"returncode":-1}],"state":"failed","task_id":"task-00000000000000000000000000000001"}`
	if err != nil || digest != expectedSHA([]byte(expected)) {
		t.Fatalf("failed receipt digest = %q, %v", digest, err)
	}
	a, _ := ProductChecksDigest([]string{"receipt-a", "receipt-b"})
	b, _ := ProductChecksDigest([]string{"receipt-b", "receipt-a"})
	if a != expectedSHA([]byte(`["receipt-a","receipt-b"]`)) || a == b {
		t.Fatalf("ordered product checks: %s %s", a, b)
	}
}

func TestClusterParentPlacementAssembly(t *testing.T) {
	worker := ports.JSONDocument(`{"objective":"fixture","scope":"fixture","authorization":"Read fixture","permissions":{"writable_roots":["/fixture/shared"]},"acceptance":[{"id":"proof","kind":"manual","description":"Inspect fixture"}]}`)
	child := ports.JSONDocument(`{"objective":"fixture","scope":"fixture","authorization":"Read fixture","permissions":{"writable_roots":["/fixture/child"]},"validation_scope":"focused","acceptance":[{"id":"proof","kind":"command","description":"Check fixture","checks":[["fixture-check","--literal=$X"]]}]}`)
	raw, err := Encode(object{"schema_version": 1, "repo": "demo", "base_ref": fixtureBase, "max_parallel": 2, "worker_contract": worker,
		"integration_node_id": "integration", "final_node_id": "integration",
		"children": []object{{"child_key": "generate", "depends_on": []string{}, "worker_contract": child, "execution_node_id": "worker"}}})
	if err != nil {
		t.Fatal(err)
	}
	source := ports.SpecSource{RepoAlias: "demo", RawSpec: raw}
	placement, err := ClusterParentPlacement(source)
	if err != nil {
		t.Fatal(err)
	}
	sites := map[ports.NodeID]ports.ParentDefinition{}
	caps := map[ports.NodeID]ports.JSONDocument{}
	for _, node := range []ports.NodeID{"integration", "worker"} {
		c, repo := fixtureCodec(t)
		source.Node = &node
		spec, err := c.NormalizeParent(context.Background(), ports.SpecNormalization{Source: source, Repository: repo})
		if err != nil {
			t.Fatal(err)
		}
		sites[node], err = ReadNodeParent(spec.Document, repo, placement)
		if err != nil {
			t.Fatal(err)
		}
		caps[node] = ports.JSONDocument(`{"runtime":{"execution_policy":"observer_only"},"fixture":true}`)
	}
	parent, err := AssembleClusterParent("demo", placement, sites, caps)
	if err != nil {
		t.Fatal(err)
	}
	if parent.Spec.Repo != sites["integration"].Spec.Repo || parent.Children[0].Spec.Repo != sites["worker"].Spec.Repo ||
		!bytes.Contains(parent.Document, []byte(`"repo_root":"demo"`)) {
		t.Fatalf("invalid placement: %#v", parent)
	}
	reloaded, err := ReadFrozenParent(parent.Document, parent.Digest, ports.Repository{Alias: "demo"})
	if err != nil || !bytes.Equal(parent.Document, reloaded.Document) {
		t.Fatalf("cluster reload = %#v, %v", reloaded, err)
	}
	preview, err := ParentValidationPreview(reloaded)
	if err != nil || !bytes.Contains(preview, []byte(`"backend":"cluster","base_commit"`)) ||
		!bytes.Contains(preview, []byte(`"bindings":{"integration":{"repo":"demo"},"worker":{"repo":"demo"}}`)) {
		t.Fatalf("cluster preview = %s, %v", preview, err)
	}
	fields, err := parseObject(preview, ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	childPreview, err := Encode(fields["children"].([]any)[0])
	if err != nil {
		t.Fatal(err)
	}
	checkValidationPreview(t, childPreview, ports.ValidationFocused, ports.JSONDocument(`[{"checks":[["fixture-check","--literal=$X"]],"description":"Check fixture","id":"proof","kind":"command"}]`))
	if !slices.Equal(reloaded.Spec.Contract.Sandbox.WritableRoots, []string{"/fixture/shared"}) || !slices.Equal(reloaded.Children[0].Spec.Contract.Sandbox.WritableRoots, []string{"/fixture/child"}) {
		t.Fatal("frozen cluster parent or child lost writable roots")
	}
	if reloaded.Spec.Contract.ValidationScope != "" || reloaded.Children[0].Spec.Contract.ValidationScope != ports.ValidationFocused {
		t.Fatal("cluster reload lost or inherited a validation scope")
	}
	caps["worker"] = ports.JSONDocument(`{"runtime":{}}`)
	_, err = AssembleClusterParent("demo", placement, sites, caps)
	if err == nil || PublicError(err).Code != ports.ErrRuntimeHandoverIncompatible {
		t.Fatalf("missing run policy error = %v", err)
	}
}

func TestParentAcceptanceCoverageFreezesExplicitReferences(t *testing.T) {
	codec, repo := fixtureCodec(t)
	parentCriterion := object{"id": "parent-proof", "kind": "manual", "description": "Verify the integration"}
	worker := func(criterion object) object {
		return object{"objective": "fixtures", "scope": "fixture scope", "authorization": "Read fixture",
			"acceptance": []object{criterion}}
	}
	root := object{"schema_version": 1, "repo": "demo", "base_ref": fixtureBase, "worker_contract": worker(parentCriterion)}
	request := func(doc object) ports.SpecNormalization {
		t.Helper()
		raw, err := Encode(doc)
		if err != nil {
			t.Fatal(err)
		}
		return ports.SpecNormalization{Source: ports.SpecSource{RepoAlias: "demo", RawSpec: raw}, Repository: repo}
	}
	if _, err := codec.NormalizeTask(t.Context(), request(root)); err != nil {
		t.Fatal(err)
	}
	criterion := object{"id": "child-proof", "kind": "manual", "description": "Verify the child"}
	root["children"] = []object{{"child_key": "child", "depends_on": []string{}, "worker_contract": worker(criterion)}}
	root["max_parallel"] = 1
	for _, refs := range [][]string{{}, {"missing"}, {"parent-proof", "parent-proof"}, {"parent-proof"}} {
		criterion["covers_parent"] = refs
		frozen, err := codec.NormalizeParent(t.Context(), request(root))
		if len(refs) != 1 || refs[0] != "parent-proof" {
			if err == nil {
				t.Fatalf("accepted invalid coverage %q", refs)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := ReadFrozenParent(frozen.Document, frozen.Digest, repo)
		if err != nil || !slices.Equal(loaded.Children[0].Spec.Contract.Acceptance[0].CoversParent, refs) {
			t.Fatalf("coverage did not survive freeze: %+v (%v)", loaded, err)
		}
	}
	delete(root, "children")
	delete(root, "max_parallel")
	parentCriterion["covers_parent"] = []string{"parent-proof"}
	if _, err := codec.NormalizeTask(t.Context(), request(root)); err == nil {
		t.Fatal("accepted parent coverage on a standalone task")
	}
}

func TestDistributedTaskSpecExamples(t *testing.T) {
	codec, repo := fixtureCodec(t)
	for _, tc := range []struct {
		path  string
		alias ports.RepoAlias
	}{
		{path: "examples/task-spec.json"},
		{path: "examples/joint-review.json"},
		{path: "examples/cross-review.json"},
		{path: "skills/ato/templates/joint-review-spec.example.json", alias: "demo"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", tc.path))
			if err != nil {
				t.Fatal(err)
			}
			_, err = codec.NormalizeTask(t.Context(), ports.SpecNormalization{
				Source:     ports.SpecSource{RawSpec: data, RepoAlias: tc.alias, SpecDirectory: repo.Root},
				Repository: repo,
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWritableRootsSubmissionSchema(t *testing.T) {
	field := func(rule object, name string) object { return rule["properties"].(object)[name].(object) }
	check := func(task object, limit int) {
		t.Helper()
		roots := field(field(field(task, "worker_contract"), "permissions"), "writable_roots")
		if roots["minItems"] != 0 || roots["maxItems"] != limit {
			t.Fatalf("writable_roots bounds = %v..%v, want 0..%d", roots["minItems"], roots["maxItems"], limit)
		}
	}
	for _, cluster := range []bool{false, true} {
		variants := submissionSchema(cluster)["oneOf"].([]object)
		check(variants[0], 16)
		check(variants[1], 16)
		check(field(variants[1], "children")["items"].(object), 16)
		if !cluster {
			check(variants[2], 0) // The repo-less workspace contract remains isolated.
		}
	}
}

func TestPushOnCompletionAndWritableRoots(t *testing.T) {
	codec, repo := fixtureCodec(t)
	raw, err := parseObject(fixture(t, "core", "spec-input.json"), ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	worker := raw["worker_contract"].(object)
	normalize := func() (ports.FrozenSpec, error) {
		data, err := Encode(raw)
		if err != nil {
			t.Fatal(err)
		}
		return codec.NormalizeTask(t.Context(), ports.SpecNormalization{Repository: repo, Source: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: data}})
	}
	for _, root := range []string{"/", "relative", "/a/../b", "/a\x00b", "/a\nb", "/a\u0085b"} {
		worker["permissions"] = object{"writable_roots": []string{root}}
		if _, err := normalize(); err == nil {
			t.Fatalf("accepted root %q", root)
		}
	}
	worker["permissions"] = object{"writable_roots": []string{"/fixture/shared"}}
	worker["commit_on_completion"] = false
	worker["push_on_completion"] = true
	if _, err := normalize(); err == nil {
		t.Fatal("accepted push without commit")
	}
	worker["commit_on_completion"] = true
	spec, err := normalize()
	if err != nil || !spec.Contract.PushOnCompletion || !slices.Equal(spec.Contract.Sandbox.WritableRoots, []string{"/fixture/shared"}) {
		t.Fatalf("delivery settings lost: %v", err)
	}
}
