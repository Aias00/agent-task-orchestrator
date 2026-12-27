// Command coredeps checks the direct imports of production source files.
package main

import (
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var corePackages = []string{
	"internal/core",
}

var contractCorePackages = []string{
	"internal/core/task", "internal/core/parent", "internal/core/runtime", "internal/core/verification", "internal/core/gitops",
}

var sourceRoots = []string{
	"internal/core",
	"internal/controlplane",
	"internal/infra",
	"internal/webhook",
	"internal/transport",
}

var compositionRoots = []string{"internal/transport/host"}

// Each exception covers one existing file and import pair. The two query
// entries preserve the status and evidence projections from cluster/queries.go.
var legacyImports = map[string][]string{
	// Move the shared credential naming and classification rules into a leaf
	// package before removing this exception.
	"internal/core/contract/worker_blocker.go":            {"internal/infra/credential"},
	"internal/controlplane/cluster/acceptance_sources.go": {"internal/controlplane/presentation"},
	"internal/controlplane/cluster/action_items.go":       {"internal/transport/auth"},
	"internal/controlplane/cluster/execution_board.go":    {"internal/transport/auth"},
	"internal/controlplane/cluster/grants.go":             {"internal/transport/catalog"},
	"internal/controlplane/cluster/queries.go":            {"internal/controlplane/presentation"},
	"internal/controlplane/cluster/query_evidence.go":     {"internal/controlplane/presentation"},
	"internal/controlplane/cluster/rpc.go":                {"internal/transport/envelope"},
	"internal/controlplane/cluster/worker_blocker.go":     {"internal/controlplane/presentation"},

	// These edges are retained while the existing Core implementation still
	// uses the persistence record helpers and provider implementations directly.
	// Keep each exception attached to one source file so a new edge cannot hide
	// behind a package-wide allowlist.
	"internal/core/task/action_items.go":                {"internal/infra/storage/record"},
	"internal/core/task/execution/execution_facts.go":   {"internal/infra/storage/record"},
	"internal/core/runtime/native.go":                   {"internal/infra/provider"},
	"internal/core/runtime/worker.go":                   {"internal/infra/provider"},
	"internal/core/application/team_resources.go":       {"internal/infra/provider"},
	"internal/core/application/team_placement.go":       {"internal/infra/provider"},
	"internal/core/application/team_native.go":          {"internal/infra/storage/record"},
	"internal/core/application/project_continuation.go": {"internal/infra/storage/record"},
	"internal/core/application/control.go":              {"internal/infra/storage/record"},
	"internal/core/parent/worker_activity.go":           {"internal/infra/storage/record"},
	"internal/core/parent/terminal_cleanup.go":          {"internal/infra/storage/record"},
	"internal/core/parent/state.go":                     {"internal/infra/storage/record"},
	"internal/core/parent/service.go":                   {"internal/infra/storage/record"},
	"internal/core/parent/requirement_coverage.go":      {"internal/infra/storage/record"},
	"internal/core/parent/readmission.go":               {"internal/infra/storage/record"},
	"internal/core/parent/pending_acceptance.go":        {"internal/infra/storage/record"},
	"internal/core/parent/local_driver.go":              {"internal/infra/storage/record"},
	"internal/core/parent/local.go":                     {"internal/infra/storage/record"},
	"internal/core/parent/legacy_query.go":              {"internal/infra/storage/record"},
	"internal/core/parent/host_check.go":                {"internal/infra/storage/record"},
	"internal/core/parent/graph.go":                     {"internal/infra/storage/record"},
	"internal/core/parent/git.go":                       {"internal/infra/storage/record"},
	"internal/core/parent/final_review_evidence.go":     {"internal/infra/storage/record"},
	"internal/core/parent/engine.go":                    {"internal/infra/storage/record"},
	"internal/core/parent/dependency_evidence.go":       {"internal/infra/storage/record"},
	"internal/core/parent/decision.go":                  {"internal/infra/storage/record"},
	"internal/core/parent/control.go":                   {"internal/infra/storage/record"},
	"internal/core/parent/conflict_repair.go":           {"internal/infra/storage/record"},
	"internal/core/parent/cleanup.go":                   {"internal/infra/storage/record"},
	"internal/core/parent/action_items.go":              {"internal/infra/storage/record"},
	"internal/core/parent/acceptance_candidate.go":      {"internal/infra/storage/record"},
	"internal/core/verification/checks.go":              {"internal/infra/provider"},
	"internal/core/verification/package.go":             {"internal/infra/provider"},
	"internal/core/verification/host_check_receipt.go":  {"internal/infra/storage/record"},
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: coredeps MODULE")
		os.Exit(2)
	}
	if err := checkImports(".", os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func checkImports(root, module string) error {
	return checkImportsWithLegacy(root, module, legacyImports)
}

func checkImportsWithLegacy(root, module string, exemptions map[string][]string) error {
	type edge struct{ file, dependency string }
	unused := make(map[edge]bool)
	for file, deps := range exemptions {
		for _, dep := range deps {
			unused[edge{file, dep}] = true
		}
	}
	var problems []error
	for _, dir := range sourceRoots {
		if _, err := os.Stat(filepath.Join(root, dir)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			problems = append(problems, err)
			continue
		}
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if err := checkFile(path, rel, module, func(dependency string) bool {
				key := edge{rel, dependency}
				_, allowed := unused[key]
				if allowed {
					unused[key] = false
				}
				return allowed
			}); err != nil {
				problems = append(problems, err)
			}
			return nil
		})
		if err != nil {
			problems = append(problems, err)
		}
	}
	for rel, deps := range exemptions {
		for _, dep := range deps {
			if unused[edge{rel, dep}] {
				problems = append(problems, fmt.Errorf("%s: unused legacy import exemption for %s", rel, dep))
			}
		}
	}
	return errors.Join(problems...)
}

func checkFile(path, rel, module string, allowed func(string) bool) error {
	files := token.NewFileSet()
	// Inspect imports regardless of the CI host's GOOS, GOARCH or build tags.
	file, err := parser.ParseFile(files, path, nil, parser.ImportsOnly)
	if err != nil {
		return err
	}
	var problems []error
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return err
		}
		local, ok := strings.CutPrefix(importPath, module+"/")
		if !ok || !restrictedImport(rel, local) {
			continue
		}
		if !allowed(local) {
			problems = append(problems, fmt.Errorf("%s:%d: forbidden direct dependency on %s", rel, files.Position(spec.Pos()).Line, importPath))
		}
	}
	return errors.Join(problems...)
}

func restrictedImport(source, dependency string) bool {
	if inLayers(source, compositionRoots...) {
		return false
	}

	if inLayers(source, "internal/core/contract") {
		return inLayers(dependency, contractCorePackages...) ||
			inLayers(dependency, "internal/infra/credential", "internal/core/application",
				"internal/controlplane", "internal/infra/storage", "internal/infra/provider",
				"internal/webhook", "internal/transport")
	}

	if inLayers(source, corePackages...) {
		return inLayers(dependency, "internal/controlplane", "internal/transport",
			"internal/infra/storage", "internal/infra/provider", "internal/webhook")
	}

	if inLayers(source, "internal/controlplane") {
		if concreteStorageImport(dependency) {
			return true
		}
		return inLayers(dependency, "internal/controlplane/presentation", "internal/transport")
	}

	return inLayers(source, "internal/infra/storage") &&
		inLayers(dependency, "internal/controlplane/presentation", "internal/transport")
}

func concreteStorageImport(path string) bool {
	return inLayers(path, "internal/infra/storage") && !inLayers(path, "internal/infra/storage/record")
}

func inLayers(path string, layers ...string) bool {
	for _, layer := range layers {
		if path == layer || strings.HasPrefix(path, layer+"/") {
			return true
		}
	}
	return false
}
