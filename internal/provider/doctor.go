package provider

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

var declarations = []ports.CapabilityDeclaration{
	{Name: "worker", Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "batch", Supported: true},
	{Name: "worker", Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "app_server", Supported: true},
	{Name: "live_input", Provider: ports.ProviderCodex, Role: ports.ProcessWorker, Protocol: "app_server", Supported: true},
	{Name: "worker", Provider: ports.ProviderClaude, Role: ports.ProcessWorker, Protocol: "batch", Supported: true},
	{Name: "worker", Provider: ports.ProviderCursor, Role: ports.ProcessWorker, Protocol: "batch", Supported: true},
	{Name: "worker", Provider: ports.ProviderPi, Role: ports.ProcessWorker, Protocol: "batch", Supported: true},
	{Name: "worker", Provider: ports.ProviderDSH, Role: ports.ProcessWorker, Protocol: "headless_ndjson", Supported: true},
	{Name: "reviewer", Provider: ports.ProviderCodex, Role: ports.ProcessReviewer, Protocol: "batch", Supported: true},
	{Name: "reviewer", Provider: ports.ProviderClaude, Role: ports.ProcessReviewer, Protocol: "batch", Supported: true},
	{Name: "reviewer", Provider: ports.ProviderAGY, Role: ports.ProcessReviewer, Protocol: "headless_json", Supported: true},
	{Name: "reviewer", Provider: ports.ProviderACPX, Role: ports.ProcessReviewer, Protocol: "acp", Supported: true},
}

func (a Adapter) Diagnose(ctx context.Context, req ports.DoctorRequest) (ports.DoctorReport, error) {
	return a.diagnose(ctx, req, declarations, !req.InspectOnly, nil)
}

func (a Adapter) diagnose(ctx context.Context, req ports.DoctorRequest, selected []ports.CapabilityDeclaration, probeIdentity bool, workerPolicy *ports.SandboxPolicy) (ports.DoctorReport, error) {
	out := ports.DoctorReport{Declarations: append([]ports.CapabilityDeclaration(nil), selected...),
		Diagnostics: []ports.CapabilityDiagnostic{}, Witnesses: []ports.CapabilityWitness{}}
	versions := map[string]*string{}
	type workerProtocol struct {
		kind      ports.ProviderKind
		transport ports.WorkerTransport
	}
	selections := map[workerProtocol]workerSelection{}
	for _, d := range out.Declarations {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		now := timeNow()
		report := ports.CapabilityDiagnostic{Declaration: d, At: &now}
		var diagnostic *ports.WorkerDiagnostic
		if workerPolicy == nil && d.Role == ports.ProcessWorker && d.Name == "worker" {
			out.WorkerDiagnostics = append(out.WorkerDiagnostics, workerDiagnostic(d))
			diagnostic = &out.WorkerDiagnostics[len(out.WorkerDiagnostics)-1]
			if d.Provider == ports.ProviderCodex && a.Config.CodexDefaultModel != "" {
				diagnostic.Model = contract.WorkerFact(ports.WorkerNotChecked, ports.WorkerConfigSource, now, "verify_model")
			}
		}
		exe := ""
		var worker *workerSelection
		switch d.Provider {
		case ports.ProviderACPX:
			if host, configured := a.acpHost(""); configured {
				exe = host.Launcher
				_, err := assets.ReadFile("assets/acpx_bridge.mjs")
				available := a.Exec != nil && a.Inspector != nil && err == nil
				report.Available = &available
			}
		case ports.ProviderDSH:
			cfg, err := a.dshSettings("", "")
			if diagnostic != nil {
				a.describeDSH(diagnostic, err == nil, now)
			}
			if err != nil {
				report.Detail = "DSH worker is unconfigured or its explicit installation settings are invalid."
			} else {
				exe = cfg.Executable
				if workerPolicy == nil && (!req.ProbeVersions || a.Config.measureRejectedWorkers) {
					available := false
					report.Available = &available
					report.Detail = "DSH requires a matching package fingerprint, configured model and credential, and a verified sandbox mode. Run doctor with version probing."
				}
				if req.ProbeVersions && !a.Config.measureRejectedWorkers {
					facts := &ports.DSHCapabilityFacts{}
					if diagnostic == nil {
						facts = nil
					}
					fingerprint, err := a.dshFingerprintWithFacts(ctx, cfg, ports.WorkerRequest{}, facts, false)
					if diagnostic != nil {
						a.describeDSHProbe(diagnostic, facts, err == nil, now)
					}
					if err == nil {
						version := dshVersion
						report.Version = &version
						report.Detail = dshFingerprintDetail(fingerprint)
						available := false
						hasCredential := a.dshCredential(cfg) != ""
						for _, mode := range []ports.SandboxMode{ports.SandboxReadOnly, ports.SandboxWorkspaceWrite} {
							if cfg.VerifiedModes[mode] != fingerprint || !hasCredential || a.Sandbox == nil || a.Inspector == nil {
								continue
							}
							sandbox, err := a.Sandbox.Diagnose(ctx, ports.SandboxRequest{Role: d.Role, Provider: d.Provider,
								Policy: ports.SandboxPolicy{Mode: mode}})
							if err != nil {
								return out, err
							}
							if diagnostic != nil {
								setWorkerSandbox(diagnostic, mode, sandboxFact(sandbox, now))
							}
							report.Detail += "; " + string(mode) + " host sandbox " + sandbox.Detail
							available = available || sandbox.Available != nil && *sandbox.Available
						}
						report.Available = &available
					} else {
						available := false
						report.Available = &available
						report.Detail = "DSH package or Node version preflight failed."
					}
				}
			}
		default:
			if d.Role == ports.ProcessWorker {
				key := workerProtocol{d.Provider, ports.WorkerTransport(d.Protocol)}
				selection, checked := selections[key]
				if !checked {
					selection = a.selectWorkerDiagnostic(ctx, key.kind, key.transport, probeIdentity, diagnostic)
					selections[key] = selection
				}
				if diagnostic != nil {
					attachSelectionFacts(diagnostic, selection, probeIdentity, now)
				}
				worker = &selection
				exe, report.Detail = worker.path, worker.detail
			} else {
				exe = a.ResolveExecutable(d.Provider)
			}
		}
		installed := exe != ""
		if worker != nil {
			installed = worker.installed
			if worker.code != ok {
				if worker.code == noExecutable {
					report.MissingCodexComponent = worker.missingCodexComponent
				}
				if diagnostic != nil && req.ProbeVersions && a.Config.measureRejectedWorkers && worker.rejected != "" {
					diagnostic.MeasuredVersion = a.rejectedWorkerVersion(ctx, worker.rejected, d.Provider, ports.WorkerTransport(d.Protocol), diagnostic)
					if diagnostic.MeasuredVersion != "" {
						report.Version = &diagnostic.MeasuredVersion
					}
				}
				available := false
				report.Installed, report.Available, report.Reason = &installed, &available, &worker.code
				out.Diagnostics = append(out.Diagnostics, report)
				continue
			}
		}
		report.Installed = &installed
		if !installed {
			reason := noExecutable
			if d.Provider == ports.ProviderACPX || d.Provider == ports.ProviderDSH {
				reason = ports.ErrUnsupportedCapability
			}
			available := false
			report.Available, report.Reason = &available, &reason
		} else {
			if !containsSecret([]byte(exe), a.secrets()) && !strings.ContainsFunc(exe, unicode.IsControl) {
				report.Path = &exe
			}
			if req.ProbeVersions && a.Config.measureRejectedWorkers && diagnostic != nil && contract.ManagedWorker(d.Provider) {
				diagnostic.MeasuredVersion, diagnostic.VersionProbe = a.measuredWorkerVersion(ctx, exe, d.Provider)
				if diagnostic.MeasuredVersion != "" {
					report.Version = &diagnostic.MeasuredVersion
					diagnostic.SelectedVersion, diagnostic.VersionSource = diagnostic.MeasuredVersion, "cli_version"
				}
			} else if req.ProbeVersions && !a.Config.measureRejectedWorkers && d.Provider != ports.ProviderDSH && d.Provider != ports.ProviderACPX {
				version, done := versions[exe]
				if !done {
					version = a.version(ctx, exe, d.Provider)
					versions[exe] = version
				}
				report.Version = version
				if diagnostic != nil {
					diagnostic.MeasuredVersion = contract.ReportedWorkerVersion(version)
					if diagnostic.SelectedVersion == "" && diagnostic.MeasuredVersion != "" {
						diagnostic.SelectedVersion, diagnostic.VersionSource = diagnostic.MeasuredVersion, "cli_version"
					}
				}
			}
			if d.Provider != ports.ProviderCodex && d.Provider != ports.ProviderACPX && d.Provider != ports.ProviderDSH {
				if a.Sandbox == nil || a.Exec == nil {
					available := false
					report.Available = &available
				} else {
					policies := []ports.SandboxPolicy{{Mode: ports.SandboxReadOnly}}
					if d.Role == ports.ProcessWorker {
						if workerPolicy != nil {
							policies = []ports.SandboxPolicy{*workerPolicy}
						} else {
							policies = append(policies, ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite})
						}
					}
					available := false
					for _, policy := range policies {
						sandbox, err := a.Sandbox.Diagnose(ctx, ports.SandboxRequest{Provider: d.Provider, Role: d.Role,
							Policy: policy})
						if err != nil {
							return out, err
						}
						if diagnostic != nil {
							setWorkerSandbox(diagnostic, policy.Mode, sandboxFact(sandbox, now))
						}
						sandbox.Declaration.Name = ports.CapabilityName(string(sandbox.Declaration.Name) + "." + string(policy.Mode))
						out.Diagnostics = append(out.Diagnostics, sandbox)
						available = available || sandbox.Available != nil && *sandbox.Available
					}
					if d.Provider == ports.ProviderPi {
						_, err := assets.ReadFile("assets/pi-path-guard.mjs")
						available = available && err == nil
					}
					report.Available = &available
				}
			}
			if a.Exec == nil || d.Provider == ports.ProviderCodex && d.Protocol == "app_server" && a.Inspector == nil {
				available := false
				report.Available = &available
			}
			if report.Available != nil && !*report.Available {
				reason := ports.ErrUnsupportedCapability
				report.Reason = &reason
			}
		}
		out.Diagnostics = append(out.Diagnostics, report)
	}
	if req.ProbeDSHProvider != nil {
		out.Diagnostics = append(out.Diagnostics, a.probeDSH(ctx, *req.ProbeDSHProvider))
	}
	return out, ctx.Err()
}

func (a Adapter) version(ctx context.Context, exe string, kind ports.ProviderKind) *string {
	stdout, _, code := a.probeExecutable(ctx, exe, kind, []string{"--version"}, 4096)
	version := strings.TrimSpace(string(stdout))
	if code != ok || len(version) > 512 || version == "" || strings.ContainsFunc(version, unicode.IsControl) ||
		containsSecret([]byte(version), a.secrets()) {
		return nil
	}
	return &version
}

// NativeWitness uses the run owner's persisted event reference. An installation
// diagnostic alone never establishes native turn or input delivery capability.
func NativeWitness(event ports.ProviderEvent, ref ports.EventRef, at time.Time) (ports.CapabilityWitness, error) {
	d := declarations[1]
	b := event.Run
	if ref.ID <= 0 || ref.SourceInstance == "" || at.IsZero() || ref.TaskID != b.Task.ID ||
		ref.RunID == nil || *ref.RunID != b.RunID || b.Attempt < 1 || b.Owner == "" || event.Native == nil ||
		!nativeID.MatchString(event.Native.ThreadID) || !nativeID.MatchString(event.Native.TurnID) ||
		b.Task.Node != nil && b.Task.Node.Instance != ref.SourceInstance {
		return ports.CapabilityWitness{}, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	switch event.Kind {
	case "native_turn_started", "native_turn_terminal":
	case "native_input_ack":
		if event.Input == nil || event.Input.State != ports.EffectApplied || event.Input.Offer.Native != *event.Native ||
			event.Input.Offer.Run.RunID != b.RunID || event.Input.Offer.Run.Attempt != b.Attempt ||
			event.Input.Offer.Run.Task.ID != b.Task.ID {
			return ports.CapabilityWitness{}, contract.Error(ports.ErrInvalidEvidence, nil)
		}
		d = declarations[2]
	default:
		return ports.CapabilityWitness{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return ports.CapabilityWitness{Declaration: d, Binding: b, Node: b.Task.Node,
		Native: event.Native, Ref: ref, State: ports.ObservationWitnessed, At: at}, nil
}

// ACPWitness describes a previously journaled ACP dispatch and its correlated
// finished response. The reference is the host's ACK or receipt event.
func ACPWitness(receipt ports.ACPReceipt, ref ports.EventRef, at time.Time) (ports.CapabilityWitness, error) {
	d := receipt.Dispatch
	b := d.Intent.Binding.Run
	native, nativeErr := decode(d.Native)
	result, resultErr := decode(receipt.Receipt)
	if nativeErr != nil || resultErr != nil || at.IsZero() || ref.ID <= 0 || ref.SourceInstance == "" ||
		ref.TaskID != b.Task.ID || ref.RunID == nil || *ref.RunID != b.RunID || b.Attempt < 1 || b.Owner == "" ||
		b.Task.Node != nil && b.Task.Node.Instance != ref.SourceInstance || !receipt.Accepted || receipt.State != ports.EffectApplied ||
		!acpUUID.MatchString(d.LaunchID) || d.Process.Leader.PID <= 1 || d.Process.PGID != d.Process.Leader.PID || d.Process.Leader.Birth == "" ||
		field[string](native, "launch_id") != d.LaunchID || field[string](result, "launch_id") != d.LaunchID ||
		field[string](result, "delivery") != "finished" || field[string](result, "transport") != "response" ||
		field[string](result, "turn_status") != "completed" || d.RecordID != string(d.Intent.RequestID) {
		return ports.CapabilityWitness{}, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	for _, key := range []string{"request_id", "record_id"} {
		if field[string](native, key) != d.RecordID || field[string](result, key) != d.RecordID {
			return ports.CapabilityWitness{}, contract.Error(ports.ErrInvalidEvidence, nil)
		}
	}
	turn, session := field[string](native, "turn_id"), field[string](native, "session_sha256")
	rpc := field[*int64](native, "rpc_id")
	if !acpUUID.MatchString(turn) || !contract.ValidSHA(ports.SHA256(session)) || rpc == nil || *rpc < 0 || *rpc >= 1<<53 ||
		turn != field[string](result, "turn_id") || session != field[string](result, "session_sha256") ||
		!equal(rpc, field[*int64](result, "rpc_id")) {
		return ports.CapabilityWitness{}, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	return ports.CapabilityWitness{Declaration: declarations[len(declarations)-1], Binding: b, Node: b.Task.Node,
		Native: &ports.NativeTurn{ThreadID: session, TurnID: turn}, Ref: ref, State: ports.ObservationWitnessed, At: at}, nil
}

// ValidatePlacement checks declarations and installed host support without
// sending a provider request or selecting alternate agents.
func (a Adapter) ValidatePlacement(ctx context.Context, spec ports.FrozenSpec, verificationOnly bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Placement shares the submission deadline. Probe only the selected roles,
	// once per declaration even if several reviewers use the same provider.
	verified := make(map[ports.CapabilityDeclaration]bool)
	check := func(kind ports.ProviderKind, role ports.ProcessRole, protocol string) error {
		for _, decl := range declarations {
			if decl.Provider != kind || decl.Role != role || string(decl.Name) != string(role) || protocol != "" && decl.Protocol != protocol {
				continue
			}
			if verified[decl] {
				return nil
			}
			report, err := a.diagnose(ctx, ports.DoctorRequest{}, []ports.CapabilityDeclaration{decl}, false, &spec.Contract.Sandbox)
			if err != nil {
				return err
			}
			for _, d := range report.Diagnostics {
				if d.Declaration != decl {
					continue
				}
				if d.Installed != nil && *d.Installed && (d.Available == nil || *d.Available) {
					verified[decl] = true
					return nil
				}
				if kind == ports.ProviderCodex && role == ports.ProcessWorker && d.Installed != nil && *d.Installed && d.Reason != nil && *d.Reason == noExecutable {
					return contract.ErrorDetail(ports.ErrUnsupportedCapability, nil, d.Detail)
				}
			}
		}
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if !verificationOnly {
		worker := contract.EffectiveWorker(spec.Contract)
		protocol := string(worker.Transport)
		if worker.Kind == ports.ProviderDSH {
			protocol = "headless_ndjson"
			policy := spec.Contract.Sandbox
			if policy.NetworkAccess != nil && !*policy.NetworkAccess {
				return contract.Error(ports.ErrUnsupportedCapability, nil)
			}
			facts, err := a.dshCapabilities(ctx)
			if err != nil {
				return err
			}
			model := facts.DefaultModel
			if worker.Model != nil {
				model = worker.Model
			}
			if model == nil || !facts.Modes[policy.Mode].Available {
				return contract.Error(ports.ErrUnsupportedCapability, nil)
			}
			if _, registered := facts.Models[*model]; !registered {
				return contract.Error(ports.ErrUnsupportedCapability, nil)
			}
		}
		if err := check(worker.Kind, ports.ProcessWorker, protocol); err != nil {
			return err
		}
	}
	if spec.Reviewer != nil {
		if len(spec.Reviewer.Members) == 0 {
			return check(spec.Reviewer.Agent.Kind, ports.ProcessReviewer, "")
		}
		for _, member := range spec.Reviewer.Members {
			if err := check(member.Agent.Kind, ports.ProcessReviewer, ""); err != nil {
				return err
			}
		}
	}
	return nil
}
