package auth

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestServiceBearerComparesEveryDigest(t *testing.T) {
	principals := map[ports.PrincipalID]Principal{
		"bot":      {Name: "bot", Token: "synthetic-fixture-bearer"},
		"operator": {Name: "operator", Token: "another-synthetic-fixture-bearer"},
		"reader":   {Name: "reader", Token: "third-synthetic-fixture-bearer"},
	}
	cfg := Config{Principals: principals}
	for _, tc := range []struct {
		token string
		want  ports.PrincipalID
	}{
		{"synthetic-fixture-bearer", "bot"}, {"wrong", ""},
	} {
		digest := sha256.Sum256([]byte(tc.token))
		count := 0
		expected := map[[sha256.Size]byte]bool{}
		for _, p := range principals {
			expected[sha256.Sum256([]byte(p.Token))] = true
		}
		got, matched := matchBearerDigest(principals, digest, func(left, right []byte) int {
			count++
			if !bytes.Equal(left, digest[:]) || len(right) != sha256.Size || !expected[[sha256.Size]byte(right)] {
				t.Fatal("unexpected digest compared")
			}
			delete(expected, [sha256.Size]byte(right))
			return subtle.ConstantTimeCompare(left, right)
		})
		if count != len(principals) || len(expected) != 0 || got.Name != tc.want || matched != (tc.want != "") {
			t.Fatalf("wrong comparison count or principal: %d, %q, %t", count, got.Name, matched)
		}
		got, err := cfg.AuthenticateBearer("Bearer " + tc.token)
		if got.Name != tc.want || (err == nil) != (tc.want != "") {
			t.Fatalf("public bearer outcome: name %q, %v", got.Name, err)
		}
	}
	count := 0
	_, matched := matchBearerDigest(principals, sha256.Sum256([]byte("fixture")), func(_, _ []byte) int {
		count++
		if count == 1 {
			return 1
		}
		return 0
	})
	if !matched || count != len(principals) {
		t.Fatalf("first comparison matched but only %d digests were visited", count)
	}
}
