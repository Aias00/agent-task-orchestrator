package platform

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestSeatbeltGeneratedExpressionProtectsSensitiveComponents(t *testing.T) {
	work := "/fixture/work-tree + [example]"
	rules := seatbeltRules(work, "/fixture/runtime", ports.SandboxWorkspaceWrite, nil, false)
	m := regexp.MustCompile(`\(regex ("(?:\\.|[^"\\])*")\)`).FindStringSubmatch(rules)
	if len(m) != 2 {
		t.Fatal("profile did not declare its path expression")
	}
	var pattern string
	if err := json.Unmarshal([]byte(m[1]), &pattern); err != nil {
		t.Fatal(err)
	}
	re, err := regexp.CompilePOSIX(pattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".git", ".claude", ".gemini", ".mcp.json", ".env", ".env.local", ".env.production", ".envrc"} {
		for _, spelling := range []string{name, strings.ToUpper(name)} {
			if !re.MatchString(filepath.Join(work, "nested", spelling, "config")) {
				t.Errorf("not covered: %s", spelling)
			}
		}
	}
	for _, ordinary := range []string{filepath.Join(work, "nested", ".env-example"), "/fixture/.claude/file"} {
		if re.MatchString(ordinary) {
			t.Errorf("unrelated path matched: %s", ordinary)
		}
	}
	if !strings.Contains(seatbeltRules(work, "/fixture/runtime", ports.SandboxReadOnly, nil, false), `(deny file-write* (subpath "`+work+`"))`) {
		t.Fatal("read-only workspace was not denied writes")
	}
}

func TestAdditionalWritableRootRules(t *testing.T) {
	roots := []string{"/fixture/one", "/fixture/two"}
	rules := seatbeltRules("/fixture/work", "/fixture/runtime", ports.SandboxWorkspaceWrite, nil, false, roots...)
	args, err := linuxPrefix(linuxSandboxMounts{
		work: "/fixture/work", run: "/fixture/runtime", home: "/fixture/home", gate: "/fixture/gate",
		mode: ports.SandboxWorkspaceWrite, writableRoots: roots,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, root := range roots {
		if !strings.Contains(rules, `(allow file-write* (require-all (subpath "`+root+`")`) {
			t.Errorf("missing Seatbelt grant for %s", root)
		}
		bound := false
		for j := 0; j+2 < len(args); j++ {
			if args[j] == "--bind" && args[j+1] == root && args[j+2] == linuxWritableRoot(i) {
				bound = true
				break
			}
		}
		if !bound {
			t.Errorf("missing bubblewrap mount for %s", root)
		}
	}
}
