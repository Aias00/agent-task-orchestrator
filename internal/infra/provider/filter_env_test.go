package provider

import (
	"slices"
	"testing"
)

func TestFilterEnvironmentDropsEmbeddedTransportCredential(t *testing.T) {
	env := []string{"RPC=long-fixture-token", "URL=https://fixture/long-fixture-token", "REUSED=long-fixture-token",
		"SHORT=prefix-ab-suffix", "EXACT=ab", "ORDINARY=keep"}
	want := []string{"SHORT=prefix-ab-suffix", "ORDINARY=keep"}
	got := Environment(env, []string{"RPC"}, []string{"long-fixture-token", "ab"})
	if !slices.Equal(got, want) {
		t.Fatalf("filtered environment = %v, want %v", got, want)
	}
}

func TestFilterEnvironmentDropsInheritedClusterCredentialCopies(t *testing.T) {
	env := []string{
		"EXACT=fixture-cluster-dsn", "URL=https://fixture/fixture-cluster-token",
		"ATO_CLUSTER_FIXTURE_DSN=fixture-cluster-dsn", "ATO_CLUSTER_FIXTURE_TOKEN=fixture-cluster-token",
		"EMBEDDED=prefix fixture-cluster-dsn suffix", "TOKEN_COPY=fixture-cluster-token", "ORDINARY=keep",
	}
	want := []string{"ORDINARY=keep"}
	if got := ControllerEnvironment(env, nil); !slices.Equal(got, want) {
		t.Errorf("filtered controller environment = %v, want %v", got, want)
	}
	if got := Environment(env, nil, nil); !slices.Equal(got, want) {
		t.Errorf("filtered provider environment = %v, want %v", got, want)
	}
}

func TestSourcesFileIsolation(t *testing.T) {
	const file = "/fixture/operator/sources.json"
	env := []string{"ALIAS=" + file, "ARG=--registry=" + file, "ATO_SOURCES_FILE=" + file, "KEEP=fixture"}
	for name, filtered := range map[string][]string{
		"executor":                        ControllerEnvironment(env, nil),
		"worker, review and verification": Environment(env, nil, nil),
	} {
		if !slices.Equal(filtered, []string{"KEEP=fixture"}) {
			t.Errorf("%s retained source registry or alias", name)
		}
	}
}
