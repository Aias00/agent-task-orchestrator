package parent

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalGitSuppressesFiltersAndBoundsOutput(t *testing.T) {
	root := t.TempDir()
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "/usr/bin/git", append([]string{"-C", root}, args...)...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				t.Fatalf("git %q: %v (%s)", args, err, exit.Stderr)
			}
			t.Fatalf("git %q: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("", "init")
	git("", "config", "filter.fixture.smudge", "false")
	git("", "config", "filter.fixture.required", "true")
	git("", "config", "merge.fixture.driver", "true")
	if got, err := localGit(t.Context(), root, "config", "--get", "merge.fixture.driver"); err != nil || got != "false" {
		t.Fatalf("merge driver configuration = %q, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitattributes"), []byte("fixture.txt filter=fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const contents = "fixture contents"
	oid := git(contents+"\n", "hash-object", "-w", "--stdin")
	if got, err := localGit(t.Context(), root, "cat-file", "--filters", "--path=fixture.txt", oid); err != nil || got != contents {
		t.Fatalf("filtered read = %q, %v", got, err)
	}

	large := git(strings.Repeat("a", (8<<20)+1), "hash-object", "-w", "--stdin")
	if got, err := localGit(t.Context(), root, "cat-file", "blob", large); err == nil || len(got) > 8<<20 {
		t.Fatalf("large output: got %d bytes, error = %v", len(got), err)
	}
	if _, err := localGit(t.Context(), root, "rev-parse", "--verify", "--quiet", "MERGE_HEAD"); !exitCode(err, 1) {
		t.Fatalf("missing merge head returned %v", err)
	}
}
