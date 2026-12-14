package presentation

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// NodeObservation projects UP-08 capability declaration/diagnostic/witness for a node row.
func (p *Projector) NodeObservation(node ports.NodeObservation) map[string]any {
	now := time.Now()
	out := map[string]any{
		"node_id":      string(node.Binding.Node),
		"cluster_id":   string(node.Binding.Cluster),
		"ready":        node.Ready,
		"current":      node.Current,
		"state":        string(node.State),
		"capacity":     node.Capacity,
		"reservations": node.Reservations,
	}
	if node.Heartbeat != nil {
		out["heartbeat_at"] = node.Heartbeat.Unix()
	}
	if node.ObservedAt != nil {
		out["observed_at"] = node.ObservedAt.Unix()
	}
	if node.Error != nil {
		out["error"] = string(*node.Error)
	}
	if len(node.RepositoryStates) > 0 {
		states := make([]map[string]any, 0, len(node.RepositoryStates))
		for _, s := range node.RepositoryStates {
			row := map[string]any{"alias": string(s.Alias), "auto_fetch_enabled": s.AutoFetchEnabled, "observed_at": s.ObservedAt.Unix()}
			if s.HeadCommit != "" {
				row["head_commit"] = string(s.HeadCommit)
			}
			if s.RemoteHeadCommit != "" {
				row["remote_head_commit"] = string(s.RemoteHeadCommit)
			}
			if s.Error != "" {
				row["error"] = string(s.Error)
			}
			states = append(states, row)
		}
		out["repository_states"] = states
	}
	out["capabilities"] = p.CapabilityBundle(node.Binding, node.Capabilities)
	if diagnostics := nodeWorkerDiagnostics(node, now); len(diagnostics) != 0 {
		out["worker_diagnostics"] = diagnostics
	}
	return out
}

// CapabilityBundle maps DoctorReport into declared/diagnosed/verified_for_binding tiers (UP-08A).
func (p *Projector) CapabilityBundle(binding ports.NodeBinding, report ports.DoctorReport) map[string]any {
	declared := make([]map[string]any, 0, len(report.Declarations))
	for _, d := range report.Declarations {
		declared = append(declared, map[string]any{
			"name":      string(d.Name),
			"provider":  string(d.Provider),
			"role":      string(d.Role),
			"protocol":  d.Protocol,
			"supported": d.Supported,
			"tier":      "declared",
		})
	}
	diagnosed := make([]map[string]any, 0, len(report.Diagnostics))
	for _, d := range report.Diagnostics {
		row := map[string]any{
			"name":     string(d.Declaration.Name),
			"provider": string(d.Declaration.Provider),
			"tier":     "diagnosed",
			"detail":   "",
		}
		if d.Installed != nil {
			row["installed"] = *d.Installed
		}
		if d.Available != nil {
			row["available"] = *d.Available
		}
		if d.Version != nil {
			if version := contract.ReportedWorkerVersion(d.Version); version != "" {
				row["version"] = version
			}
		}
		if d.Reason != nil {
			row["reason"] = string(*d.Reason)
		}
		if d.At != nil {
			row["observed_at"] = d.At.Unix()
		}
		diagnosed = append(diagnosed, row)
	}
	witnesses := make([]map[string]any, 0, len(report.Witnesses))
	for _, w := range report.Witnesses {
		witnesses = append(witnesses, capabilityWitness(binding, w))
	}
	return map[string]any{
		"version":   schemaVersion,
		"declared":  declared,
		"diagnosed": diagnosed,
		"witnesses": witnesses,
	}
}

func capabilityWitness(site ports.NodeBinding, w ports.CapabilityWitness) map[string]any {
	out := map[string]any{
		"version":  schemaVersion,
		"node_id":  string(site.Node),
		"adapter":  string(w.Declaration.Provider),
		"protocol": w.Declaration.Protocol,
		"state":    witnessTier(w.State),
		"ops": map[string]any{
			"trace_page":        opSupport(w.Declaration.Supported),
			"steer":             "unknown",
			"tool_lifecycle_v1": "unsupported",
		},
		"observed_at": w.At.Unix(),
		"role":        string(w.Declaration.Role),
		"name":        string(w.Declaration.Name),
	}
	if w.Node != nil {
		out["binding_node"] = string(w.Node.Node)
	}
	if w.Native != nil {
		out["native_thread"] = w.Native.ThreadID
	}
	out["event_id"] = w.Ref.ID
	return out
}

func witnessTier(state ports.Observation) string {
	switch state {
	case ports.ObservationWitnessed:
		return "verified_for_binding"
	case ports.ObservationUnsupported:
		return "unsupported"
	case ports.ObservationUnavailable:
		return "unavailable"
	default:
		return "unknown"
	}
}

func opSupport(supported bool) string {
	if supported {
		return "supported"
	}
	return "unsupported"
}

// Nodes maps authorized node observations for status/runtime surfaces.
func (p *Projector) Nodes(nodes []ports.NodeObservation) map[string]any {
	items := make([]map[string]any, 0, len(nodes))
	for _, n := range nodes {
		items = append(items, p.NodeObservation(n))
	}
	return map[string]any{"nodes": items, "observed_at": timeNowUnix()}
}

func timeNowUnix() int64 {
	return time.Now().Unix()
}
