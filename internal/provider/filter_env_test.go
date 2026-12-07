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
