package provider

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestWorkflowWorkerEnvironmentDropsControllerCredentials(t *testing.T) {
	a := Adapter{Config: Config{Env: []string{
		"PATH=/synthetic", "ATO_SERVER_TOKEN_FIXTURE=synthetic-private-value",
		"COPIED=prefix synthetic-private-value", "CODEX_THREAD_ID=origin", "ATO_CLUSTER_DSN=fixture-dsn",
		"PGPASSWORD=fixture-password", "PGSSLKEY=fixture-key", "PGPASSFILE=fixture-passfile", "PROVIDER_SETTING=model",
	}}}
	run := t.TempDir()
	want := []string{"PATH=/synthetic", "PROVIDER_SETTING=model", "TMPDIR=" + filepath.Join(run, "tmp")}
	if got := a.env(run); !slices.Equal(got, want) {
		t.Fatalf("worker environment: %q, want %q", got, want)
	}
}
