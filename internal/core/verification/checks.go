// Package verification implements independent host checks and read-only reviews.
package verification

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
)

type Checks struct {
	Exec                      ports.Exec
	Tx                        ports.VerificationTx
	Tasks                     ports.TaskRows
	Products                  ports.Products
	FullDiff                  func(context.Context, ports.Worktree) (ports.DiffView, error)
	Env                       []string
	TransportCredentialNames  []string
	TransportCredentialValues []string
	Handoffs                  ports.HostCheckHandoffTx
}

var _ ports.HostChecks = Checks{}

func equalCriterion(a, b ports.Criterion) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.Description == b.Description &&
		a.ContractSource == b.ContractSource && a.Precheck == b.Precheck && a.FinalOnly == b.FinalOnly && a.RequiresLoopback == b.RequiresLoopback &&
		slices.Equal(a.CoversParent, b.CoversParent) && slices.EqualFunc(a.Checks, b.Checks, slices.Equal[[]string])
}

func (c Checks) RunChecks(ctx context.Context, req ports.CheckRequest) (out ports.CheckSet, err error) {
	if c.Exec == nil || c.Tasks == nil || c.Products == nil || req.Dispatch == nil && c.Tx == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	b := req.Binding
	id := b.Task.ID
	row, err := c.Tasks.Task(ctx, id)
	if err != nil {
		return out, err
	}
	if row.Stop {
		return out, contract.Error(ports.ErrStopped, &id)
	}
	if row.Worktree == nil || row.Worktree.Task.ID != req.Worktree.Task.ID || req.Worktree.Task.ID != id ||
		row.Worktree.Base != req.Worktree.Base || row.Worktree.Path != req.Worktree.Path ||
		strings.TrimPrefix(row.Worktree.Ref, "refs/heads/") != strings.TrimPrefix(req.Worktree.Ref, "refs/heads/") || b.Attempt < 1 ||
		!slices.EqualFunc(row.Spec.Contract.Acceptance, req.Criteria, equalCriterion) ||
		!contract.ValidSHA(req.Inputs.Digest) || req.Snapshot == nil || !contract.ValidProduct(*req.Snapshot) {
		return out, contract.Error(ports.ErrBindingChanged, &id)
	}
	req.Criteria = row.Spec.Contract.Acceptance
	wt := *row.Worktree
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	// The stored path and ref above identify the admitted checkout. Replacement
	// generations use a physical checkout ID distinct from the logical task ID.
	if checkout := req.Worktree.Task.LocalTaskID; checkout != nil {
		if string(*checkout) != filepath.Base(wt.Path) {
			return out, contract.Error(ports.ErrBindingChanged, &id)
		}
		wt.Task.LocalTaskID = checkout
	}
	protected := row.Spec.CheckFiles != nil
	registry, registered := c.Tx.(ports.CheckExecutionTx)
	if req.CheckFilesSHA256 != row.Spec.CheckFilesDigest() {
		return out, contract.Error(ports.ErrBindingChanged, &id)
	}
	if protected && (req.Handoff != 0 || b.Task.Node != nil || !registered) {
		return out, contract.ErrorDetail(ports.ErrUnsupportedCapability, &id, "check_files requires a local host execution receipt without delegation.")
	}
	if err := RequireCheckFiles(ctx, c.Products, wt, row.Spec); err != nil {
		return out, err
	}
	product, err := c.Products.Snapshot(ctx, wt)
	if err != nil {
		return out, err
	}
	snapshotFresh := false
	dispatch := req.Dispatch
	if (dispatch == nil || protected) && (product.ID != *req.Snapshot || product.Base != wt.Base) {
		return out, contract.Error(ports.ErrProductChanged, &id)
	}
	if dispatch == nil {
		ref, err := c.Tx.OpenCheckDispatch(ctx, req)
		if err != nil {
			return out, err
		}
		dispatch = &ref
	}
	if stopTx, ok := c.Tx.(ports.VerificationExitTx); ok && req.Dispatch == nil && req.Hooks.Started != nil {
		started := false
		start := req.Hooks.Started
		req.Hooks.Started = func(g ports.ProcessGroup) error {
			if err := start(g); err != nil {
				return err
			}
			started = true
			return nil
		}
		defer func() {
			var api *ports.APIError
			if !errors.As(err, &api) ||
				(api.Code != ports.ErrStopped && !(protected && (api.Code == ports.ErrGuardrailViolation || api.Code == ports.ErrProductChanged))) {
				return
			}
			call, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			r, readErr := c.Tasks.Run(call, b.RunID)
			if readErr == nil && r.Executor != nil {
				readErr = stopTx.SettleVerificationExit(call, ports.VerificationExit{Run: b, Dispatch: *dispatch,
					Executor: *r.Executor, Reason: api.Code, Unissued: !started})
			}
			if readErr != nil {
				err = errors.Join(err, readErr)
			}
		}()
	}
	binding := ports.ProofBinding{TaskID: id, RunID: &b.RunID, Attempt: &b.Attempt, ProductID: req.Snapshot,
		Base: &wt.Base, Input: &req.Inputs, Generation: b.Task.Generation}
	out = ports.CheckSet{Run: b, Binding: binding, Dispatch: dispatch, Passed: true, ExpectedInputs: req.Inputs,
		Receipts: []ports.CheckReceipt{}, CheckFilesSHA256: req.CheckFilesSHA256}
	reused, delegated, candidate, err := c.reusableHandoff(ctx, req, row, product)
	var covered []string
	if err == nil && req.Handoff == 0 && !protected {
		delegated, candidate, covered, err = c.delegatedChecks(ctx, req)
	}
	if err != nil {
		return out, err
	}
	out.DelegatedCandidate = candidate
	env, secrets := c.checkEnvironment()
	if registered &&
		slices.ContainsFunc(req.Criteria, func(criterion ports.Criterion) bool {
			return criterion.Kind == ports.CommandCriterion && reused[criterion.ID] == nil && !slices.Contains(covered, criterion.ID)
		}) {
		// The dispatch anchors task, run, criteria, authority and frozen
		// input. This additional digest binds the actual process setup.
		profile, err := json.Marshal(struct {
			Worktree    ports.Worktree
			Product     ports.ProductID
			Environment []string
			Role        ports.ProcessRole
			MaxOutput   int
		}{wt, product.ID, env, ports.ProcessCheck, 8 << 20})
		if err != nil {
			return out, err
		}
		claim := req
		claim.Dispatch = dispatch
		if err = registry.StartCheckExecution(ctx, claim, contract.SHA256(profile)); err != nil {
			return out, err
		}
	}
	changed := product.ID != *req.Snapshot || product.Base != wt.Base
	probed := false
	for _, criterion := range row.Spec.Contract.Acceptance {
		if criterion.Kind != ports.CommandCriterion {
			continue
		}
		receipt := ports.CheckReceipt{Criterion: criterion.ID, State: "passed", Invocations: []ports.CheckInvocation{},
			Proof: ports.ProofRef{Source: ports.ProofHostCheck, Instance: dispatch.SourceInstance, Event: dispatch, Binding: binding}}
		excerpts := []string{}
		var emptySelection bool
		var selectionHints []string
		if product.ID != *req.Snapshot || product.Base != wt.Base {
			receipt.Proof.Binding.ProductID = nil
		}
		if slices.Contains(covered, criterion.ID) {
			receipt.Delegated = delegated
			for _, argv := range criterion.Checks {
				receipt.Invocations = append(receipt.Invocations, ports.CheckInvocation{Argv: slices.Clone(argv), Passed: true})
			}
			digest, err := contract.CheckEvidenceDigest(row.Spec, binding, receipt)
			if err != nil {
				return out, err
			}
			receipt.Proof.ReceiptID = string(digest)
			out.Receipts = append(out.Receipts, receipt)
			continue
		}
		for index, args := range criterion.Checks {
			argv := slices.Clone(args)
			process := ports.ExecRequest{Role: ports.ProcessCheck, Argv: argv,
				Directory: wt.Path, Env: env, NewSession: true, MaxOutputBytes: 8 << 20}
			var result ports.ProcessResult
			saved := reused[criterion.ID]
			if saved != nil {
				receipt.Delegated = delegated
				prior := saved[index]
				if prior.Result == ports.HostCheckSkipped || prior.ExitCode == nil {
					return out, contract.Error(ports.ErrInvalidEvidence, &id)
				}
				result = ports.ProcessResult{Code: prior.Code, ExitCode: prior.ExitCode, Stdout: []byte(prior.Excerpt)}
			} else {
				if err := RequireCheckFiles(ctx, c.Products, wt, row.Spec); err != nil {
					return out, err
				}
				if protected && changed {
					return out, contract.Error(ports.ErrProductChanged, &id)
				}
				snapshotFresh = false
				result, err = c.invoke(ctx, id, process, req.Hooks)
				if err != nil {
					return out, err
				}
			}
			code, exit := checkExit(result)
			combined := append(slices.Clone(result.Stdout), result.Stderr...)
			if len(combined) == 0 && result.ExitCode == nil {
				combined = []byte("[check invocation failed]")
			}
			passed := code == platform.OK && exit == 0
			receipt.Invocations = append(receipt.Invocations, ports.CheckInvocation{Argv: argv, ExitCode: exit, Passed: passed})
			excerpts = append(excerpts, excerpt(combined, secrets))
			if goSelectionMiss(argv, combined) {
				emptySelection = true
			} else if saved == nil && result.ExitCode != nil && !result.Truncated {
				// A reused receipt contains only an excerpt. Compare names against
				// the original stream before trimming it for display.
				if hint := goSelectionHint(args, result.Stdout, index+1); hint != "" {
					selectionHints = append(selectionHints, excerpt([]byte(hint), secrets))
				}
			}
			if !snapshotFresh {
				product, err = c.Products.Snapshot(ctx, wt)
				if err != nil {
					return out, err
				}
				snapshotFresh = true
			}
			if product.ID != *req.Snapshot || product.Base != wt.Base {
				receipt.Proof.Binding.ProductID = nil
				changed = true
			}
			if !passed {
				receipt.State = "failed"
				receipt.Diagnostic = &ports.CheckDiagnostic{CommandIndex: len(receipt.Invocations), Code: code, ExitCode: exit}
				if contract.CheckImplementationExit(code, exit) {
					contract.IdentifyCheckFailure(receipt.Diagnostic, string(provider.Redact(combined, secrets)), wt.Path, checkTempDir(env))
				} else if saved == nil && row.Spec.Contract.VerificationPolicy == ports.VerificationFingerprintV1 && !probed && !changed &&
					!ports.IsCheckEnvironmentCode(code) {
					probed = true
					process.MaxOutputBytes = 8192
					if err := RequireCheckFiles(ctx, c.Products, wt, row.Spec); err != nil {
						return out, err
					}
					snapshotFresh = false
					probe, err := c.invoke(ctx, id, process, req.Hooks)
					if err != nil {
						return out, err
					}
					probeCode, probeExit := checkExit(probe)
					relation := "changed"
					switch {
					case probeCode == platform.OK && probeExit == 0:
						relation = "passed"
					case probeCode == code && probeExit == exit:
						relation = "reproduced_exit"
					}
					receipt.Diagnostic.Probe = &ports.CheckFailureProbe{Code: probeCode, ExitCode: probe.ExitCode, Result: relation}
					product, err = c.Products.Snapshot(ctx, wt)
					if err != nil {
						return out, err
					}
					snapshotFresh = true
					if product.ID != *req.Snapshot || product.Base != wt.Base {
						receipt.Proof.Binding.ProductID = nil
						changed = true
					}
				}
				out.Passed = false
				break
			}
		}
		// Keep selector hints visible even when a later command fills the excerpt.
		if emptySelection {
			selectionHints = append(selectionHints, "[ATO] Go reported no tests to run for a filtered package. Verify the test selector.")
		}
		excerpts = append(excerpts, selectionHints...)
		receipt.Excerpt = excerpt([]byte(strings.Join(excerpts, "\n")), nil)
		digest, err := contract.CheckEvidenceDigest(row.Spec, binding, receipt)
		if err != nil {
			return out, err
		}
		receipt.Proof.ReceiptID = string(digest)
		out.Receipts = append(out.Receipts, receipt)
	}
	if err := checkStop(ctx, id, req.Hooks); err != nil {
		return out, err
	}
	if err := RequireCheckFiles(ctx, c.Products, wt, row.Spec); err != nil {
		return out, err
	}
	if !snapshotFresh {
		product, err = c.Products.Snapshot(ctx, wt)
		if err != nil {
			return out, err
		}
	}
	if candidate != nil {
		var current ports.HostCheckCandidate
		if req.Handoff == 0 {
			observer, ok := c.Products.(ports.HostCheckCandidateObserver)
			if !ok {
				return out, contract.Error(ports.ErrUnsupportedCapability, nil)
			}
			current, err = observer.ObserveHostCheckCandidate(ctx, wt)
		} else {
			current, err = ObserveHostCheckCandidate(ctx, c.Products, wt)
		}
		if err != nil {
			return out, err
		}
		changed = changed || current != *candidate
	}
	if changed || product.ID != *req.Snapshot || product.Base != wt.Base {
		out.Passed = false
		code := ports.ErrProductChanged
		fullDiff := c.FullDiff
		if fullDiff == nil {
			if full, ok := c.Products.(ports.FullProductDiff); ok {
				fullDiff = full.FullDiff
			}
		}
		if fullDiff != nil {
			diff, err := fullDiff(ctx, wt)
			if err == nil && len(task.GuardrailViolations(row.Spec.Guardrails, diff.Files)) > 0 {
				code = ports.ErrGuardrailViolation
			}
		}
		out.Failure = &code
	}
	if req.Dispatch == nil {
		if err := c.Tx.SaveChecks(ctx, out); err != nil {
			return out, err
		}
		if out.Failure != nil {
			return out, contract.Error(*out.Failure, &id)
		}
	}
	return out, nil
}

func (c Checks) checkEnvironment() ([]string, []string) {
	env := c.Env
	if env == nil {
		env = os.Environ()
	}
	explicit := slices.Clone(c.TransportCredentialValues)
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if slices.Contains(c.TransportCredentialNames, name) {
			explicit = append(explicit, value)
		}
	}
	secrets := provider.Secrets(env, explicit)
	env = provider.Environment(env, c.TransportCredentialNames, c.TransportCredentialValues)
	return env, secrets
}

func (c Checks) delegatedChecks(ctx context.Context, req ports.CheckRequest) (*ports.EventRef, *ports.HostCheckCandidate, []string, error) {
	ledger, ok := c.Tasks.(ports.HostCheckHandoffTx)
	observer, observes := c.Products.(ports.HostCheckCandidateObserver)
	if !ok || !observes {
		return nil, nil, nil, nil
	}
	h, err := ledger.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: req.Binding.Task.ID})
	if err != nil {
		return nil, nil, nil, err
	}
	if h.Continuation == nil || h.Continuation.Assessment == nil || !task.HostCheckInputMatches(h, req.Binding.RunID, req.Inputs) {
		return nil, nil, nil, nil
	}
	candidate, err := observer.ObserveHostCheckCandidate(ctx, req.Worktree)
	if err != nil {
		return nil, nil, nil, err
	}
	covered := task.HostCheckPassedCriteria(h, candidate)
	if len(covered) == 0 {
		return nil, nil, nil, nil
	}
	return &h.Receipt.Event, &candidate, covered, nil
}

func (c Checks) invoke(ctx context.Context, id ports.TaskID, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	if err := checkStop(ctx, id, hooks); err != nil {
		return ports.ProcessResult{}, err
	}
	result, err := c.Exec.Run(ctx, req, hooks)
	if stopErr := checkStop(ctx, id, hooks); stopErr != nil {
		return result, stopErr
	}
	var api *ports.APIError
	if result.Code == ports.ErrStopped || errors.As(err, &api) && api.Code == ports.ErrStopped {
		return result, contract.Error(ports.ErrStopped, &id)
	}
	if errors.Is(err, platform.ErrProcessUnknown) || result.Cleanup == ports.ProcessUnknown ||
		err == nil && result.Cleanup != ports.ProcessExited && result.Cleanup != ports.ProcessAbsent {
		return result, contract.Error(ports.ErrCleanupBlocked, &id)
	}
	return result, nil
}

func checkExit(result ports.ProcessResult) (ports.ErrorCode, int) {
	code, exit := result.Code, -1
	if result.ExitCode != nil {
		exit = *result.ExitCode
	}
	if code == "" || code == platform.OK && exit != 0 {
		code = platform.ProcessError
	}
	return code, exit
}

func checkTempDir(env []string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], "TMPDIR="); ok {
			return value
		}
	}
	return ""
}

func checkStop(ctx context.Context, task ports.TaskID, hooks ports.ExecHooks) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if hooks.Stop == nil {
		return nil
	}
	stop, err := hooks.Stop(ctx)
	if stop {
		return contract.Error(ports.ErrStopped, &task)
	}
	return err
}

func excerpt(data []byte, secrets []string) string {
	text := strings.ToValidUTF8(string(provider.Redact(data, secrets)), "\uFFFD")
	runes := []rune(text)
	if len(runes) > 8192 {
		runes = runes[len(runes)-8192:]
	}
	return string(runes)
}

// Recognize the project runner and simple shell commands without evaluating
// shell input. This is an excerpt hint only, never a source of approval.
const shellGoTest = `(?:go[ \t]+test|(?:(?:sh|bash)[ \t]+)?(?:\./)?scripts/run_go_tests\.sh)`

var wrappedGoTest = regexp.MustCompile(`(?:^|[\n;|&(])[ \t]*` + shellGoTest + `[ \t]+([^\n;|&)]*)`)

func goCheckArgs(argv []string) (args []string, runner bool) {
	if len(argv) < 2 {
		return nil, false
	}
	switch filepath.Base(argv[0]) {
	case "go":
		if argv[1] == "test" {
			return argv[2:], false
		}
	case "run_go_tests.sh":
		if isProjectRunner(argv[0]) {
			return argv[1:], true
		}
	case "sh", "bash":
		if isProjectRunner(argv[1]) {
			return argv[2:], true
		}
	}
	return nil, false
}

func goCheckScript(argv []string) string {
	if len(argv) >= 3 && (filepath.Base(argv[0]) == "sh" || filepath.Base(argv[0]) == "bash") &&
		strings.HasPrefix(argv[1], "-") && strings.Contains(argv[1], "c") {
		return argv[2]
	}
	return ""
}

func filteredGoCheck(argv []string) bool {
	if args, _ := goCheckArgs(argv); args != nil {
		return hasRunFilter(args)
	}
	for _, match := range wrappedGoTest.FindAllStringSubmatch(goCheckScript(argv), -1) {
		if hasRunFilter(strings.Fields(match[1])) {
			return true
		}
	}
	return false
}

func isProjectRunner(path string) bool {
	return path == "scripts/run_go_tests.sh" || strings.HasSuffix(path, "/scripts/run_go_tests.sh")
}

func hasRunFilter(args []string) bool {
	for _, arg := range args {
		if arg == "-args" || arg == "--" {
			break
		}
		if arg == "-run" || strings.HasPrefix(arg, "-run=") {
			return true
		}
	}
	return false
}

// A failed shell assertion can follow a successful Go invocation with no
// selected tests. Do not treat packages without test files as missed tests.
func goSelectionMiss(argv []string, output []byte) bool {
	if !filteredGoCheck(argv) {
		return false
	}
	for line := range strings.SplitSeq(string(output), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "{") {
			var ev struct{ Action, Package, Test, Output string }
			if json.Unmarshal([]byte(line), &ev) != nil || ev.Action != "output" || ev.Package == "" || ev.Test != "" {
				continue
			}
			line = strings.TrimSpace(ev.Output)
		}
		if line == "testing: warning: no tests to run" || (strings.HasPrefix(line, "ok\t") || strings.HasPrefix(line, "ok  \t")) && strings.HasSuffix(line, "[no tests to run]") {
			return true
		}
	}
	return false
}
