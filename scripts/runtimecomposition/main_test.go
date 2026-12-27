package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckAllowsHostConstructionAndRuntimeFixtures(t *testing.T) {
	root := fixture(t, map[string]string{
		"internal/transport/host/executor.go": `package host
import rt "example.org/ato/internal/core/runtime"
func newExecutor() *rt.Executor { return &rt.Executor{Rows: 1} }`,
		"internal/core/runtime/executor_test.go": `package runtime
var _ = Executor{Rows: 1}`,
		"internal/core/runtime/executor_external_test.go": `package runtime_test
import . "example.org/ato/internal/core/runtime"
func configure() { e := &Executor{}; e.Rows = 1 }`,
		"internal/testkit/integrationtests/composition_test.go": `package integrationtests
import rt "example.org/ato/internal/core/runtime"
func configure() { e := &rt.Executor{}; e.Workers = nil }`,
		"internal/consumer/inspect.go": `package consumer
import rt "example.org/ato/internal/core/runtime"
func inspect(executor *rt.Executor) int { return executor.Rows }
func shadow(executor *rt.Executor) {
	if executor := new(struct{ Rows int }); executor.Rows == 0 {
		executor.Rows = 1
	}
}`,
	})
	if err := check(root); err != nil {
		t.Fatal(err)
	}
}

func TestCheckReportsResolvedLiteralsAndWrites(t *testing.T) {
	root := fixture(t, map[string]string{
		"internal/consumer/fixture.go": `package consumer
import rt "example.org/ato/internal/core/runtime"
type fixture struct { executor *rt.Executor }
func (f fixture) current() *rt.Executor { return f.executor }`,
		"internal/consumer/composition_test.go": `package consumer
import alias "example.org/ato/internal/core/runtime"
type executorAlias = alias.Executor
var _ = &executorAlias{
	Rows: 1,
}
var _ = []*alias.Executor{{Rows: 1}}
func wire(holder fixture) {
	holder.executor.Rows = 2
	inferred := holder.current()
	inferred.Workers["test"] = 3
	clear(inferred.Workers)
	_ = &inferred.Rows
}`,
		"internal/consumer/cross_file_test.go": `package consumer
func rewire(holder fixture) {
	holder.executor.Rows++
}`,
		"internal/testkit/integrationtests/helper.go": `package integrationtests
import rt "example.org/ato/internal/core/runtime"
func unexpected(executor *rt.Executor) *int { return &executor.Rows }`,
		"internal/consumer/external_test.go": `package consumer_test
import . "example.org/ato/internal/core/runtime"
var _ = Executor{}
var _ = "Executor{Rows: 3}"`,
		"internal/core/runtime/extra/composition.go": `package extra
import "example.org/ato/internal/core/runtime"
var _ = runtime.Executor{}`,
		"internal/transport/host/executor.go": `package host
import rt "example.org/ato/internal/core/runtime"
func newExecutor(e *rt.Executor) *rt.Executor {
	e.Rows = 1
	return &rt.Executor{}
}
func other() *rt.Executor { return &rt.Executor{} }`,
		"internal/transport/other/executor.go": `package other
import rt "example.org/ato/internal/core/runtime"
func newExecutor() *rt.Executor { return &rt.Executor{} }`,
	})
	want := []string{
		"internal/consumer/composition_test.go:4: construct runtime.Executor",
		"internal/consumer/composition_test.go:7: construct runtime.Executor",
		"internal/consumer/composition_test.go:9: wire runtime.Executor.Rows",
		"internal/consumer/composition_test.go:11: wire runtime.Executor.Workers",
		"internal/consumer/composition_test.go:12: wire runtime.Executor.Workers",
		"internal/consumer/composition_test.go:13: wire runtime.Executor.Rows",
		"internal/consumer/cross_file_test.go:3: wire runtime.Executor.Rows",
		"internal/consumer/external_test.go:3: construct runtime.Executor",
		"internal/core/runtime/extra/composition.go:3: construct runtime.Executor",
		"internal/testkit/integrationtests/helper.go:3: wire runtime.Executor.Rows",
		"internal/transport/host/executor.go:4: wire runtime.Executor.Rows",
		"internal/transport/host/executor.go:7: construct runtime.Executor",
		"internal/transport/other/executor.go:3: construct runtime.Executor",
	}
	requireDiagnostics(t, check(root), want)
}

func TestCheckBoundsExistingBootstrapWiring(t *testing.T) {
	root := fixture(t, map[string]string{
		"internal/transport/host/bootstrap.go": `package host
import rt "example.org/ato/internal/core/runtime"
func Bootstrap(services struct{ Executor *rt.Executor }, cfg struct{ Guest *int }) {
	services.Executor.GuestTestConfigured = cfg.Guest != nil
	services.Executor.GuestTestConfigured = cfg.Guest != nil
	services.Executor.GuestTestConfigured = true
}
func other(services struct{ Executor *rt.Executor }, cfg struct{ Guest *int }) {
	services.Executor.GuestTestConfigured = cfg.Guest != nil
}`,
	})
	requireDiagnostics(t, check(root), []string{
		"internal/transport/host/bootstrap.go:5: wire runtime.Executor.GuestTestConfigured",
		"internal/transport/host/bootstrap.go:6: wire runtime.Executor.GuestTestConfigured",
		"internal/transport/host/bootstrap.go:9: wire runtime.Executor.GuestTestConfigured",
	})
}

func requireDiagnostics(t *testing.T, err error, want []string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected composition diagnostics")
	}
	got := strings.Split(err.Error(), "\n")
	if len(got) != len(want) {
		t.Fatalf("expected %d diagnostics, got %v", len(want), err)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("diagnostic %q, expected prefix %q", got[i], want[i])
		}
	}
}

func fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files["go.mod"] = "module example.org/ato\n\ngo 1.25.0\n"
	files["internal/core/runtime/executor.go"] = `package runtime
type Executor struct {
	Rows int
	Workers map[string]int
	GuestTestConfigured bool
}`
	for name, source := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
