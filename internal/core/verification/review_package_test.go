package verification

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewJSONRedactsDecodedStrings(t *testing.T) {
	const secret = "private-value"
	redact := func(s string) string { return public(s, []string{secret}, nil) }
	cmd := "export PATH=\"/opt/tools/bin:$PATH\" ENABLED=1\nrun --name \"测试\""
	raw := json.RawMessage(`{"count":9007199254740993,"password":"private","args":["token=\"two words\"","private-value"]}`)
	got := reviewJSON(map[string]any{"checks": [][]string{{"sh", "-ec", cmd}}, "inputs": raw}, redact)
	var data struct {
		Checks [][]string
		Inputs struct {
			Count    int64
			Password string
			Args     []string
		}
	}
	if err := json.Unmarshal([]byte(got), &data); err != nil {
		t.Fatal(err)
	}
	if data.Inputs.Count != 9007199254740993 || data.Inputs.Password != "[redacted]" ||
		!slices.Equal(data.Inputs.Args, []string{"token=[redacted]", "[redacted]"}) ||
		data.Checks[0][2] != strings.Replace(cmd, "/opt/tools/bin:$PATH", "[host-path]", 1) {
		t.Fatalf("incorrect review JSON: %s", got)
	}
	if reviewJSON(map[string]int{secret: 1}, redact) != "" {
		t.Fatal("unsafe key retained or renamed")
	}
}

func TestCompactReviewClaimsKeepsTypedEvidence(t *testing.T) {
	blockers := []ports.Finding{{ID: "R1", Severity: "blocker", RequiredFix: "item empty | src/a.go#Read | reject\noriginal one\nvariant two"}}
	pkg := ports.ReviewPackage{RepairItems: contract.RepairItems(blockers)}
	for i, item := range pkg.RepairItems {
		c := ports.WorkerRepairCheck{ItemID: item.ID, Verified: true, Path: "src/a.go", Lines: "L1-L2", Observation: "result " + item.ID}
		if i == 0 {
			c.Target = &ports.RepairTarget{File: c.Path, Operation: "Read"}
		}
		if i == 2 {
			c.Path = "src/b.go"
		}
		pkg.WorkerChecks = append(pkg.WorkerChecks, c)
	}
	for _, structured := range []bool{false, true} {
		pkg.Structured = structured
		data, ok := compactReviewClaims(pkg, blockers)
		if !ok {
			t.Fatal("no compact representation")
		}
		files := data["files"].([]string)
		rows := data["rows"].([][6]any)
		if len(rows) != 3 || !slices.Equal(files, []string{"src/a.go", "src/b.go"}) {
			t.Fatal("lost a row or file")
		}
		for i, c := range pkg.WorkerChecks {
			row := rows[i]
			if row[0] != c.ItemID || row[1] != c.Verified || files[row[2].(int)] != c.Path || row[3] != c.Lines || row[4] != c.Observation || row[5] != c.Target {
				t.Fatal("lost claim data")
			}
		}
		for _, bad := range []func(*ports.ReviewPackage){
			func(p *ports.ReviewPackage) { p.RepairItems[0].Requirement = "changed" },
			func(p *ports.ReviewPackage) { p.WorkerChecks = p.WorkerChecks[1:] },
			func(p *ports.ReviewPackage) { p.WorkerChecks[0].Verified = false },
			func(p *ports.ReviewPackage) { p.WorkerChecks[0].ItemID = p.WorkerChecks[1].ItemID },
		} {
			probe := pkg
			probe.RepairItems = slices.Clone(pkg.RepairItems)
			probe.WorkerChecks = slices.Clone(pkg.WorkerChecks)
			bad(&probe)
			if _, ok := compactReviewClaims(probe, blockers); ok {
				t.Fatal("compacted ambiguous repair")
			}
		}
	}
}
