package contract

import (
	"bytes"
	"context"
	"maps"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestValidationScopeDispatch(t *testing.T) {
	ctx := context.Background()
	codec, repo := fixtureCodec(t)
	raw, err := parseObject(fixture(t, "core", "spec-input.json"), ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	worker := raw["worker_contract"].(object)
	req := ports.SpecNormalization{Repository: repo, Source: ports.SpecSource{RepoAlias: repo.Alias}}
	normalize := func(t *testing.T, raw object) (ports.FrozenSpec, ports.SpecNormalization, error) {
		t.Helper()
		request := req
		doc, err := Encode(raw)
		if err != nil {
			t.Fatal(err)
		}
		request.Source.RawSpec = doc
		spec, err := codec.NormalizeTask(ctx, request)
		return spec, request, err
	}

	original, request, err := normalize(t, raw)
	if err != nil {
		t.Fatal(err)
	}
	originalView, err := ValidationPreview(original, request)
	if err != nil || bytes.Contains(originalView, []byte(`"validation_scope"`)) || bytes.Contains(originalView, []byte(`"acceptance"`)) {
		t.Fatalf("omitted scope changed the preview: %s, %v", originalView, err)
	}
	golden := bytes.TrimSuffix(fixture(t, "core", "spec-current.golden.json"), []byte("\n"))
	old, err := ReadFrozenTask(golden, expectedSHA(golden), ports.Repository{}, fixtureTree)
	if err != nil || old.Contract.ValidationScope != "" || !bytes.Equal(old.Document, golden) || old.Digest != expectedSHA(golden) {
		t.Fatalf("historical bytes or digest changed: %s, %s, %v", old.Document, old.Digest, err)
	}
	criteria, err := CriteriaDocument(original.Contract.Acceptance)
	if err != nil {
		t.Fatal(err)
	}
	digests := map[ports.SHA256]bool{original.Digest: true}
	for _, scope := range []ports.ValidationScope{ports.ValidationFocused, ports.ValidationFull} {
		t.Run(string(scope), func(t *testing.T) {
			scoped := maps.Clone(raw)
			scoped["worker_contract"] = combine(worker, object{"validation_scope": scope})
			spec, request, err := normalize(t, scoped)
			if err != nil {
				t.Fatal(err)
			}
			if spec.Contract.ValidationScope != scope || digests[spec.Digest] || spec.Digest != SHA256(spec.Document) {
				t.Fatalf("incorrect frozen scope or digest: %s, %s", spec.Document, spec.Digest)
			}
			digests[spec.Digest] = true
			persisted := append([]byte(" \n"), spec.Document...)
			for _, reload := range []func() (ports.FrozenSpec, error){
				func() (ports.FrozenSpec, error) { return ReadFrozenTask(persisted, spec.Digest, repo, fixtureTree) },
				func() (ports.FrozenSpec, error) { return codec.ReplayTask(ctx, request, persisted, spec.Digest) },
			} {
				recovered, err := reload()
				if err != nil || recovered.Contract.ValidationScope != scope || !bytes.Equal(recovered.Document, persisted) || recovered.Digest != spec.Digest {
					t.Fatalf("incorrect frozen recovery: %s, %v", recovered.Document, err)
				}
			}
			preview, err := ValidationPreview(spec, request)
			if err != nil {
				t.Fatal(err)
			}
			checkValidationPreview(t, preview, scope, criteria)
		})
	}
	t.Run("reject_invalid_values", func(t *testing.T) {
		for _, scope := range []any{"unknown", "", " focused ", nil, 1, []string{"focused"}} {
			scoped := maps.Clone(raw)
			scoped["worker_contract"] = combine(worker, object{"validation_scope": scope})
			if _, _, err := normalize(t, scoped); err == nil || PublicError(err).Code != ports.ErrInvalidSpec {
				t.Errorf("validation_scope %v accepted: %v", scope, err)
			}
		}
	})
}

func checkValidationPreview(t *testing.T, doc ports.JSONDocument, scope ports.ValidationScope, criteria ports.JSONDocument) {
	t.Helper()
	preview, err := parseObject(doc, ports.ErrInvalidJSON)
	if err != nil {
		t.Fatal(err)
	}
	checks, err := Encode(preview["acceptance"])
	if err != nil || preview["validation_scope"] != string(scope) || !bytes.Equal(checks, criteria) {
		t.Fatalf("validation preview changed scope or acceptance: %s, %v", doc, err)
	}
}
