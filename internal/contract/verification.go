package contract

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

var (
	goFailedTest        = regexp.MustCompile(`^\s*--- FAIL:\s+([^\s(]+)`)
	goFailedPackage     = regexp.MustCompile(`^FAIL\s+([^\s\[]+)(?:\s|$)`)
	goBuildPackage      = regexp.MustCompile(`^# ([^\s]+)(?: \[.*\])?$`)
	goCompilerLocation  = regexp.MustCompile(`\.go:[0-9]+(?::[0-9]+)?:`)
	failureName         = regexp.MustCompile(`^[\pL\pN_./~@%+,:= <>-]{1,256}$`)
	unstableFailureText = []struct {
		pattern     *regexp.Regexp
		replacement string
	}{
		{regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`), ""},
		{regexp.MustCompile(`(?:/private)?/(?:var/folders/[^/\s]+/[^/\s]+/T|tmp|var/tmp)(?:/[^\s:)'"]+)*`), "<tmp>"},
		{regexp.MustCompile(`\b0x[0-9a-fA-F]+\b`), "<address>"},
		{regexp.MustCompile(`(?i)\b(pid|port)([\s:=]+)[0-9]+\b`), "${1}${2}<number>"},
		{regexp.MustCompile(`(?i)((?:localhost|127\.0\.0\.1|\[::1\]|0\.0\.0\.0):)[0-9]+\b`), "${1}<port>"},
		{regexp.MustCompile(`\b[0-9]+(?:\.[0-9]+)?(?:ns|µs|μs|ms|s|m|h)\b`), "<duration>"},
	}
)

// IdentifyCheckFailure receives only redacted output from the failed invocation.
// Native Go events take precedence over text summaries of the same invocation.
func IdentifyCheckFailure(d *ports.CheckDiagnostic, output, cwd, temp string) {
	names := make(map[string]bool)
	add := func(kind, value string) {
		if failureName.MatchString(value) && len(names) < 256 {
			names[kind+":"+value] = true
		}
	}
	var event struct{ Action, Package, Test string }
	hasTest := false
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "{") {
			event.Action, event.Package, event.Test = "", "", ""
			if json.Unmarshal([]byte(line), &event) == nil && event.Action == "fail" {
				add("package", event.Package)
				if event.Test != "" {
					add("test", event.Package+"/"+event.Test)
					hasTest = true
				}
			}
		}
	}
	if len(names) == 0 {
		for line := range strings.SplitSeq(output, "\n") {
			switch {
			case strings.Contains(line, "--- FAIL:"):
				if m := goFailedTest.FindStringSubmatch(line); m != nil {
					add("test", m[1])
					hasTest = true
				}
			case strings.HasPrefix(line, "FAIL"):
				if m := goFailedPackage.FindStringSubmatch(line); m != nil {
					add("package", m[1])
				}
			case strings.HasPrefix(line, "# "):
				if m := goBuildPackage.FindStringSubmatch(line); m != nil {
					add("package", m[1])
				}
			}
		}
	}
	for name := range names {
		d.FailureIDs = append(d.FailureIDs, name)
	}
	slices.Sort(d.FailureIDs)
	if hasTest {
		return
	}
	if len(d.FailureIDs) != 0 {
		// Distinct compiler errors in the same package should have distinct
		// fingerprints. Source line shifts do not change the diagnostic.
		var diagnostics []string
		for line := range strings.SplitSeq(output, "\n") {
			if goCompilerLocation.MatchString(line) {
				diagnostics = append(diagnostics, goCompilerLocation.ReplaceAllString(line, ".go:"))
			}
		}
		slices.Sort(diagnostics)
		output = strings.Join(slices.Compact(diagnostics), "\n")
	}
	for _, path := range []string{cwd, temp} {
		if len(path) > 1 {
			output = strings.ReplaceAll(output, path+"/", "")
		}
	}
	for _, rule := range unstableFailureText {
		output = rule.pattern.ReplaceAllString(output, rule.replacement)
	}
	if normalized := strings.Join(strings.Fields(output), " "); normalized != "" {
		d.OutputSHA256 = SHA256([]byte(normalized))
	}
}

func CheckVerificationIssue(c ports.CheckReceipt) (ports.VerificationIssue, error) {
	d := c.Diagnostic
	issue := ports.VerificationIssue{
		VerificationIssueKey: ports.VerificationIssueKey{Criterion: c.Criterion},
		Attribution:          ports.VerificationUnknown, Responsible: "controller",
		Basis: "exit_not_attributable", ExitClass: "unknown", Code: d.Code,
		CommandIndex: d.CommandIndex, ReceiptID: c.Proof.ReceiptID, CheckRowID: c.Proof.RowID, Probe: d.Probe,
	}
	var signature ports.SHA256
	switch {
	case ports.IsCheckEnvironmentCode(d.Code) && d.ExitCode == -1:
		issue.Attribution, issue.Responsible, issue.Basis, issue.ExitClass = ports.VerificationHostEnvironment, "execution_host", "structured_host_error", "host_launch"
	case CheckImplementationExit(d.Code, d.ExitCode):
		issue.Attribution, issue.Responsible, issue.Basis, issue.ExitClass = ports.VerificationImplementation, "worker", "nonzero_command_exit", "nonzero"
		issue.Identifiers = d.FailureIDs
		signature = d.OutputSHA256
	case d.Code == "PROCESS_ERROR" && d.ExitCode < -1:
		issue.ExitClass = "signal"
	}
	return finishVerificationIssue(issue, signature)
}

func CheckImplementationExit(code ports.ErrorCode, exit int) bool {
	// The ATO gate and shells also use 125–127 for launch failures.
	return code == "PROCESS_ERROR" && exit > 0 && (exit < 125 || exit > 127)
}

func GuardrailVerificationIssue(signature ports.SHA256) (ports.VerificationIssue, error) {
	return finishVerificationIssue(ports.VerificationIssue{
		VerificationIssueKey: ports.VerificationIssueKey{Criterion: "@guardrails"},
		Attribution:          ports.VerificationImplementation, Responsible: "worker",
		Code: ports.ErrGuardrailViolation, ExitClass: "guardrail", Basis: "frozen_guardrail_violation",
	}, signature)
}

func CheckBatchVerificationIssue(code ports.ErrorCode) (ports.VerificationIssue, error) {
	return finishVerificationIssue(ports.VerificationIssue{
		VerificationIssueKey: ports.VerificationIssueKey{Criterion: "@check_batch"},
		Attribution:          ports.VerificationUnknown, Responsible: "controller",
		Code: code, ExitClass: "invalidated", Basis: "product_changed_during_checks",
	}, "")
}

func finishVerificationIssue(issue ports.VerificationIssue, signature ports.SHA256) (ports.VerificationIssue, error) {
	digest, err := Digest([]any{"verification_fingerprint_v1", issue.Criterion, issue.ExitClass,
		issue.Code, issue.CommandIndex, issue.Identifiers, signature})
	issue.Fingerprint = digest
	return issue, err
}
