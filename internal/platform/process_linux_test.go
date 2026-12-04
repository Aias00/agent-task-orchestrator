package platform

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

func TestLinuxStatWithParenthesesInComm(t *testing.T) {
	want := fmt.Sprintf("%x", sha256.Sum256([]byte("321:abcd-ef01:654321")))
	for _, threads := range []int{1, 2} {
		fields := []string{
			"Z", "42", "321", "321", "0", "0", "0", // fields 3–9: state through flags
			"0", "0", "0", "0", "0", "0", "0", "0", "0", "0", // fields 10–19
			fmt.Sprint(threads), "0", "654321", "0", // fields 20–23
		}
		raw := "321 (strange name ) x) " + strings.Join(fields, " ")
		info, err := parseLinuxStat(raw)
		if err != nil || info.parent != 42 || info.pgid != 321 || info.zombie != (threads == 1) || info.stamp != "654321" {
			t.Fatalf("bad observation with %d threads: %+v, %v", threads, info, err)
		}
		info.stamp = "abcd-ef01:" + info.stamp
		if actual := info.identity(321); actual.Birth != want {
			t.Fatalf("birth %s, expected %s", actual.Birth, want)
		}
	}
}
