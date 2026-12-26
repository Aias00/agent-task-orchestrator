package contract_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func initTemplateTestRepo(t *testing.T, files map[string]string) (contract.Codec, ports.Repository) {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "/usr/bin/git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-q")
	for rel, body := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()}
	repo, err := codec.ResolveRepository(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	repo.Alias = "demo"
	return codec, repo
}

func TestExpandTaskTemplateDeterministicAndValidForAllFiveKinds(t *testing.T) {
	codec, repo := initTemplateTestRepo(t, map[string]string{
		"internal/demo/demo_test.go": "package demo\n",
	})

	for _, kind := range contract.SupportedTaskTemplates() {
		req := ports.TaskTemplateExpandRequest{
			Kind:       kind,
			Repo:       "demo",
			BaseRef:    "HEAD",
			Objective:  "Complete " + string(kind) + " workflow safely.",
			Scope:      "Only internal/demo/ files.",
			Checks:     [][]string{{"go", "test", "./internal/demo/..."}},
			CheckFiles: []string{"internal/demo/demo_test.go"},
		}
		p1, err := contract.ExpandTaskTemplate(req)
		if err != nil {
			t.Fatalf("kind %s expand 1 failed: %v", kind, err)
		}
		p2, err := contract.ExpandTaskTemplate(req)
		if err != nil {
			t.Fatalf("kind %s expand 2 failed: %v", kind, err)
		}
		if !p1.ReadyToFreeze {
			t.Fatalf("kind %s expected ReadyToFreeze, clarifications=%+v", kind, p1.ClarificationsNeeded)
		}
		if string(p1.SpecDocument) != string(p2.SpecDocument) || p1.Provenance.Digest != p2.Provenance.Digest {
			t.Fatalf("kind %s non-deterministic expansion: digest1=%s digest2=%s", kind, p1.Provenance.Digest, p2.Provenance.Digest)
		}
		// Must validate cleanly against the real ATO contract normalizer.
		frozen, err := codec.NormalizeTask(t.Context(), ports.SpecNormalization{
			Source:     ports.SpecSource{RepoAlias: repo.Alias, RawSpec: p1.SpecDocument},
			Repository: repo,
		})
		if err != nil {
			t.Fatalf("kind %s expanded contract failed NormalizeTask: %v\ndoc=%s", kind, err, string(p1.SpecDocument))
		}
		if frozen.Digest == "" || frozen.CheckFiles == nil || len(frozen.CheckFiles.Files) != 1 {
			t.Fatalf("kind %s unexpected frozen spec: digest=%q check_files=%+v", kind, frozen.Digest, frozen.CheckFiles)
		}
	}
}

func TestReleaseTemplateNeverGrantsPushOrPublishPermissions(t *testing.T) {
	p, err := contract.ExpandTaskTemplate(ports.TaskTemplateExpandRequest{
		Kind:                      ports.TemplateRelease,
		Repo:                      "demo",
		BaseRef:                   "HEAD",
		Objective:                 "Prepare v2.13 release changelog and verification.",
		Scope:                     "CHANGELOG.md and docs/ only.",
		Checks:                    [][]string{{"go", "test", "./..."}},
		RequestCommitOnCompletion: true,
		RequestPushOnCompletion:   true,
	})
	if err != nil {
		t.Fatalf("ExpandTaskTemplate(release) failed: %v", err)
	}
	if p.Permissions.PushOnCompletion || p.Permissions.CommitOnCompletion || p.Permissions.NetworkAccess {
		t.Fatalf("release template must never auto-grant push/commit/network: %+v", p.Permissions)
	}
	if !slices.Contains(p.Permissions.DeniedCapabilities, "git_push") || !slices.Contains(p.Permissions.DeniedCapabilities, "git_tag") {
		t.Fatalf("expected denied push/tag capabilities, got %v", p.Permissions.DeniedCapabilities)
	}
	if len(p.ManualAcceptanceItems) == 0 {
		t.Fatal("release template must require manual human verification")
	}
}

func TestExpandTaskTemplatePrefilledFactsAndConflictClarification(t *testing.T) {
	p, err := contract.ExpandTaskTemplate(ports.TaskTemplateExpandRequest{
		Kind:      ports.TemplateBugfix,
		Objective: "Fix nil deref in parser.",
		Scope:     "internal/parser/ only.",
		Checks:    [][]string{{"go", "test", "./internal/parser/..."}},
		PrefilledFacts: map[string]string{
			"repo":     "ato",
			"base_ref": "main",
			"scope":    "internal/other/",
		},
	})
	if err != nil {
		t.Fatalf("ExpandTaskTemplate failed: %v", err)
	}
	if p.ReadyToFreeze {
		t.Fatal("expected ReadyToFreeze=false when scope conflicts with prefilled fact")
	}
	if len(p.ClarificationsNeeded) != 1 || p.ClarificationsNeeded[0].Field != "scope" || p.ClarificationsNeeded[0].Status != "conflict" {
		t.Fatalf("expected only scope conflict clarification, got %+v", p.ClarificationsNeeded)
	}
}

func TestExpandParentDAGTemplateRoleDecouplingAndVersionDiff(t *testing.T) {
	codec, repo := initTemplateTestRepo(t, map[string]string{
		"internal/task/question_test.go":           "package task\n",
		"internal/contract/task_templates_test.go": "package contract_test\n",
	})
	reqV1 := ports.TaskTemplateExpandRequest{
		Kind:              ports.TemplateFeature,
		Version:           "v1",
		Repo:              "demo",
		BaseRef:           "HEAD",
		Objective:         "Ship structured clarification feature.",
		Scope:             "internal/ and web/workbench/.",
		Checks:            [][]string{{"go", "test", "./internal/task/..."}},
		CheckFiles:        []string{"internal/task/question_test.go"},
		AvailableAdapters: []string{string(ports.ProviderCursor), string(ports.ProviderCodex)}, // 2-vendor worker setup without Claude
		Children: []ports.TaskTemplateChildInput{
			{ChildKey: "backend", Role: ports.RoleRigorousBackend, Objective: "Implement backend validation", Checks: [][]string{{"go", "test", "./internal/task/..."}}},
			{ChildKey: "ui", DependsOn: []string{"backend"}, Role: ports.RoleCoordinatorVisual, Objective: "Update workbench panel", Checks: [][]string{{"node", "--test"}}},
		},
	}
	p1, err := contract.ExpandTaskTemplate(reqV1)
	if err != nil {
		t.Fatalf("ExpandTaskTemplate v1 failed: %v", err)
	}
	if !p1.ParentDAG || p1.ResolvedRoles[ports.RoleCoordinatorVisual].Kind != ports.ProviderCursor || p1.ResolvedRoles[ports.RoleRigorousBackend].Kind != ports.ProviderCodex {
		t.Fatalf("unexpected 2-vendor role mapping: %+v", p1.ResolvedRoles)
	}
	if advisor := contract.ResolveRoleAgent(ports.RoleReadOnlyAdvisor, nil, []string{string(ports.ProviderAGY), string(ports.ProviderCodex)}); advisor.Kind != ports.ProviderAGY {
		t.Fatalf("expected read-only advisor to map to agy, got %+v", advisor)
	}
	if _, err := codec.NormalizeParent(t.Context(), ports.SpecNormalization{
		Source:     ports.SpecSource{RepoAlias: repo.Alias, RawSpec: p1.SpecDocument},
		Repository: repo,
	}); err != nil {
		t.Fatalf("expanded parent DAG failed NormalizeParent: %v\ndoc=%s", err, string(p1.SpecDocument))
	}

	reqV2 := reqV1
	reqV2.Version = "v2"
	reqV2.Checks = [][]string{{"go", "test", "./internal/task/..."}, {"go", "vet", "./internal/task/..."}}
	reqV2.CheckFiles = []string{"internal/task/question_test.go", "internal/contract/task_templates_test.go"}
	reqV2.AvailableAdapters = []string{"claude", "codex"}
	p2, err := contract.ExpandTaskTemplate(reqV2)
	if err != nil {
		t.Fatalf("ExpandTaskTemplate v2 failed: %v", err)
	}
	diff := contract.DiffTaskTemplatePreviews(p1, p2)
	if diff.FromVersion != "v1" || diff.ToVersion != "v2" {
		t.Fatalf("diff versions = %+v", diff)
	}
	if len(diff.RolesChanged) == 0 || len(diff.ChecksAdded) != 1 || len(diff.CheckFilesAdded) != 1 {
		t.Fatalf("unexpected template diff: %+v", diff)
	}
}
