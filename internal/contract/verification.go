package contract

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

var (
	goFailedTest        = regexp.MustCompile(`^\s*--- FAIL:\s+([^\s(]+)`)
	goFailedPackage     = regexp.MustCompile(`^FAIL\s+([^\s\[]+)(?:\s|$)`)
	goBuildPackage      = regexp.MustCompile(`^# ([^\s]+)( \[[^\s]+\])?$`)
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
		{regexp.MustCompile(`\b[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?(?:Z|[+-][0-9]{2}:[0-9]{2})\b`), "<timestamp>"},
		{regexp.MustCompile(`\b(?:[0-9]+(?:\.[0-9]+)?(?:ns|µs|μs|ms|s|m|h))+\b`), "<duration>"},
	}
)

// IdentifyCheckFailure receives only redacted output from the failed invocation.
// Native Go events take precedence over text summaries of the same invocation.
func IdentifyCheckFailure(d *ports.CheckDiagnostic, output, cwd, temp string) {
	const maxFailureLines = 256
	names := make(map[string]struct{})
	add := func(kind, value string) {
		if failureName.MatchString(value) {
			names[kind+":"+value] = struct{}{}
		}
	}
	hasTest := false
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		// Go's event keys are case-sensitive. Struct decoding also accepts
		// lowercase keys, which can misidentify unrelated JSON as Go output.
		var event map[string]json.RawMessage
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		var action, pkg, test string
		if json.Unmarshal(event["Action"], &action) != nil {
			continue
		}
		switch action {
		case "fail":
			if json.Unmarshal(event["Package"], &pkg) != nil || !failureName.MatchString(pkg) {
				continue
			}
			add("package", pkg)
			if json.Unmarshal(event["Test"], &test) == nil && test != "" && failureName.MatchString(pkg+"/"+test) {
				add("test", pkg+"/"+test)
				hasTest = true
			}
		case "build-fail":
			if json.Unmarshal(event["ImportPath"], &pkg) == nil {
				add("package", pkg)
			}
		}
	}
	if len(names) == 0 {
		var buildPackage string
		for line := range strings.SplitSeq(output, "\n") {
			if buildPackage != "" && goCompilerLocation.MatchString(line) {
				add("package", buildPackage)
			}
			buildPackage = ""
			switch {
			case strings.Contains(line, "--- FAIL:"):
				if m := goFailedTest.FindStringSubmatch(line); m != nil && failureName.MatchString(m[1]) {
					add("test", m[1])
					hasTest = true
				}
			case strings.HasPrefix(line, "FAIL"):
				if m := goFailedPackage.FindStringSubmatch(line); m != nil {
					add("package", m[1])
				}
			case strings.HasPrefix(line, "# "):
				if m := goBuildPackage.FindStringSubmatch(line); m != nil {
					if m[2] != "" || strings.Contains(m[1], "/") {
						add("package", m[1])
					} else {
						buildPackage = m[1]
					}
				}
			}
		}
	}
	d.FailureIDs, d.OutputSHA256 = nil, ""
	for name := range names {
		d.FailureIDs = append(d.FailureIDs, name)
	}
	slices.Sort(d.FailureIDs)
	d.FailureIDs = d.FailureIDs[:min(maxFailureLines, len(d.FailureIDs))]
	if hasTest {
		return
	}
	if len(d.FailureIDs) != 0 {
		// Distinct compiler errors in the same package should have distinct
		// fingerprints. Source line shifts do not change the diagnostic.
		var diagnostics []string
		for line := range strings.SplitSeq(output, "\n") {
			if goCompilerLocation.MatchString(line) {
				line = goCompilerLocation.ReplaceAllString(line, ".go:")
				diagnostics = append(diagnostics, normalizedFailureText(line, cwd, temp))
			}
		}
		if len(diagnostics) == 0 {
			for line := range strings.SplitSeq(output, "\n") {
				if normalized := normalizedFailureText(line, cwd, temp); normalized != "" {
					diagnostics = append(diagnostics, normalized)
				}
			}
		}
		if len(diagnostics) > 0 {
			slices.Sort(diagnostics)
			diagnostics = slices.Compact(diagnostics)
			d.OutputSHA256 = SHA256([]byte(strings.Join(diagnostics[:min(maxFailureLines, len(diagnostics))], " ")))
			return
		}
	}
	if normalized := normalizedFailureText(output, cwd, temp); normalized != "" {
		d.OutputSHA256 = SHA256([]byte(normalized))
	}
}

func normalizedFailureText(output, cwd, temp string) string {
	cwd, temp = filepath.Clean(cwd), filepath.Clean(temp)
	// Remove the more specific prefix first if one directory contains the other.
	if len(temp) > len(cwd) {
		cwd, temp = temp, cwd
	}
	for _, path := range []string{cwd, temp} {
		if filepath.IsAbs(path) && path != string(filepath.Separator) {
			output = strings.ReplaceAll(output, path+string(filepath.Separator), "")
		}
	}
	for _, rule := range unstableFailureText {
		output = rule.pattern.ReplaceAllString(output, rule.replacement)
	}
	return strings.Join(strings.Fields(output), " ")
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
