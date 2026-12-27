package parent

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// A failed final host check or review can retain a candidate without granting
// artifact status. Record its identity so a later run can explain the change.
func withFinalCandidate(p *ports.Product, status ports.StatusView, manifest ports.IntegrationManifest, report ports.ChildReport) (ports.ChildReport, error) {
	b := report.Run.Binding
	fields := record.Get[record.Object](record.Object{"view": status.Document}, "view")
	observed := record.Get[record.Object](fields, "product")
	if p == nil || p.Run.RunID != b.RunID || p.Run.Task.ID != b.Task.ID ||
		status.Task.Task.ID != b.Task.ID || b.Task.Generation == nil || !ports.Equal(status.Task.Task.Generation, b.Task.Generation) ||
		record.Get[ports.ProductID](observed, "product_id") != p.ID || record.Get[ports.RunID](observed, "run_id") != b.RunID ||
		p.Base != manifest.Base || !contract.ValidProduct(p.ID) || p.Tree == nil || !contract.ValidOID(*p.Tree) {
		return report, nil
	}
	candidate := ports.DependencyProduct{ChildName: b.Task.ChildName, TaskID: b.Task.ID, RunID: b.RunID,
		Generation: *b.Task.Generation, ProductID: p.ID, Tree: *p.Tree}
	if p.Commit != nil && contract.ValidOID(*p.Commit) {
		candidate.Commit = *p.Commit
	}
	doc := reportFields(report)
	if err := doc.Set("acceptance_candidate", candidate); err != nil {
		return report, err
	}
	var err error
	report.Document, err = contract.Encode(doc)
	return report, err
}
