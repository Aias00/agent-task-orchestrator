package platform

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

func TestLinuxStatWithParenthesesInComm(t *testing.T) {
	raw := "321 (strange name ) x) Z 42 321 321 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 654321 0"
	info, err := parseLinuxStat(raw)
	if err != nil || info.parent != 42 || info.pgid != 321 || !info.zombie || info.stamp != "654321" {
		t.Fatalf("bad observation %+v, %v", info, err)
	}
	info.stamp = "abcd-ef01:" + info.stamp
	want := fmt.Sprintf("%x", sha256.Sum256([]byte("321:abcd-ef01:654321")))
	if actual := info.identity(321); actual.Birth != want {
		t.Fatalf("birth %s, expected %s", actual.Birth, want)
	}
}
