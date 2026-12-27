package task

import (
	"net/netip"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
)

var resultKeyBlock = regexp.MustCompile(`(?is)-----BEGIN [^-]*PRIVATE KEY-----.*?(?:-----END [^-]*PRIVATE KEY-----|$)`)
var resultPrivate = regexp.MustCompile(`(?i)(?:(?:token|secret|password|api[_-]?key|authorization)\s*[:=]\s*[^\n]*|-----BEGIN[^\n]*)`)
var resultLocation = regexp.MustCompile(`(?i)(?:[a-z]+://[^\s]+|[a-z]:[\\/][^\s]+|(?:^|[^a-zA-Z0-9_.])/[^\s]+)`)

// Git is also a proper noun. Require an option or subcommand before
// suppressing the rest of a line, including inline and quoted commands.
// Cover single-word Git commands explicitly and dashed commands by shape.
const resultGitCommand = `git[ \t]+(?:-|[a-z0-9_-]+[ \t]+-|(?:` +
	`add|am|annotate|apply|archimport|archive|backfill|bisect|blame|branch|bugreport|bundle|checkout|cherry|clean|clone|` +
	`column|commit|config|credential|cvsexportcommit|cvsimport|cvsserver|daemon|describe|diagnose|diff|difftool|` +
	`fetch|fsck|gc|grep|help|history[ \t]+(?:drop|fixup|reword|split)|hook|init|instaweb|` +
	`lfs|log|mailinfo|mailsplit|maintenance|merge|mergetool|mktag|mktree|mv|notes|p4|pickaxe|prune|pull|push|` +
	`quiltimport|rebase|reflog|refs|remote|repack|replace|replay|repo|rerere|reset|restore|revert|rm|shell|shortlog|` +
	`show|stage|stash|status|stripspace|submodule|subtree|survey|svn|switch|tag|var|version|whatchanged|` +
	`worktree|[a-z0-9]+-[a-z0-9-]+)\b)`

var resultCommand = regexp.MustCompile(`(?i)\b(?:go[ \t]+test|(?:npm|curl|sudo|bash)[ \t]+|sh[ \t]+-|` + resultGitCommand + `)[^\n]*`)

// Keep whole words to avoid consuming a hexadecimal prefix of prose.
// Dots belong only to numeric IPv4 tail components. Prose punctuation and
// Markdown stay outside the candidate; hyphens are allowed within a zone.
var resultIPv6 = regexp.MustCompile(`[a-zA-Z0-9:]+(?:\.[0-9]+){0,3}(?:%[a-zA-Z0-9_-]+)?`)

// Maximal hexadecimal runs supplement the fixed boundary candidates for
// adjacent prose. Check each run once, never all of its substrings.
var resultIPv6Hex = regexp.MustCompile(`[0-9a-fA-F:]+(?:\.[0-9]+){0,3}(?:%[a-zA-Z0-9_-]+)?`)
var resultAddress = regexp.MustCompile(`(?:\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b|(?i:\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.(?:internal|local|lan)\b))`)

// ResultText retains prose and relative paths, filtering dangerous fragments.
func ResultText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 4096 || credential.Contains(s) || strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
		return ""
	}
	s = resultKeyBlock.ReplaceAllString(s, "[omitted]")
	s = resultCommand.ReplaceAllString(s, "[omitted]")
	s = resultPrivate.ReplaceAllString(s, "[omitted]")
	s = resultLocation.ReplaceAllString(s, "[omitted]")
	s = resultIPv6.ReplaceAllStringFunc(s, omitResultIPv6)
	s = resultAddress.ReplaceAllString(s, "[omitted]")
	return s
}

func ResultPath(s string) bool {
	if s == "" || len(s) > 240 || s != strings.TrimSpace(s) || path.Clean(s) != s ||
		path.IsAbs(s) || s == "." || s == ".." || strings.HasPrefix(s, "../") ||
		strings.ContainsAny(s, "\\:") || strings.ContainsFunc(s, unicode.IsControl) {
		return false
	}
	// Inspect the original path. Separators are not shell argument boundaries.
	return !credential.Contains(s) && !strings.Contains(strings.ToLower(s), "secret") &&
		!resultAddress.MatchString(s) && !resultPrivate.MatchString(s) && !resultCommand.MatchString(s)
}

// Check four fixed interpretations, never arbitrary substrings. Overlapping
// legal addresses are ambiguous, so redact their union rather than leak a tail.
func omitResultIPv6(token string) string {
	if strings.Count(token, ":") < 2 {
		return token
	}
	const hex = "0123456789abcdefABCDEF"
	type span struct{ start, end int }
	var spans []span
	add := func(start, end int) bool {
		if start < 0 || start >= end {
			return false
		}
		if address, err := netip.ParseAddr(token[start:end]); err == nil && address.Is6() {
			spans = append(spans, span{start, end})
			return true
		}
		return false
	}
	first, last := strings.IndexByte(token, ':'), strings.LastIndexByte(token, ':')
	add(0, len(token))
	// Numeric labels are also ambiguous with hextets. Evaluate their right
	// candidate too; bare numeric suffixes are not unambiguous ports.
	label := first > 0
	rightComplete := false
	if label {
		rightComplete = add(first+1, len(token))
	}
	suffixOK, shortProse := false, false
	if last >= 0 {
		suffix := token[last+1:]
		suffixOK = suffix == "" || suffix[0] >= 'a' && suffix[0] <= 'z' || suffix[0] >= 'A' && suffix[0] <= 'Z' || strings.Trim(suffix, hex) == ""
		// A zone belongs to the complete address, never to a short prose
		// suffix. Keep it in the maximal candidate even if a prefix parsed.
		shortProse = !strings.Contains(suffix, "%") && suffix != "" && strings.Trim(suffix, hex) != "" && len(suffix)-len(strings.TrimLeft(suffix, hex)) < 4 && (suffix[0] >= 'a' && suffix[0] <= 'z' || suffix[0] >= 'A' && suffix[0] <= 'Z')
		if suffixOK {
			add(0, last)
			if label {
				add(first+1, last)
			}
		}
	}
	// Retain short English suffixes such as :done. Otherwise maximal hex runs
	// also detect addresses glued to prose and longer legal interpretations.
	lexicalStart := 0
	if len(spans) > 0 && first > 0 && strings.TrimLeft(token[:first], hex) != "" && strings.IndexFunc(token[:first], func(r rune) bool { return !unicode.IsLetter(r) }) < 0 {
		lexicalStart = first + 1
	}
	// Scan complete candidates and the fixed prefix before the final colon.
	// A retained short English suffix bounds only the terminal scan; it must
	// never suppress scanning address data glued to prose on the left.
	scan := func(start, end int) {
		if end <= start {
			return
		}
		for _, bounds := range resultIPv6Hex.FindAllStringIndex(token[start:end], -1) {
			// Truncating an invalid run must not manufacture an isolated ::.
			// Genuine unspecified addresses are already fixed candidates.
			if end < len(token) && token[start+bounds[0]:start+bounds[1]] == "::" {
				continue
			}
			add(start+bounds[0], start+bounds[1])
		}
	}
	separator := last > 0 && (token[last-1] != ':' || last > 1 && token[last-2] == ':')
	end := len(token)
	if shortProse && separator {
		end = last
	}
	scan(lexicalStart, end)
	if suffixOK && separator && last != end {
		start := lexicalStart
		// A complete right-hand address already binds a short label tail. Do
		// not turn its final hextet into a suffix and extend into that label.
		// A full four-digit hextet glued to prose still needs the wider scan.
		if rightComplete && first > 0 && strings.TrimLeft(token[:first], hex) != "" {
			tail := len(token[:first]) - len(strings.TrimRight(token[:first], hex))
			if tail < 4 {
				start = max(start, first+1)
			}
		}
		scan(start, last)
	}

	// A short suffix is only a prose interpretation if an address supports
	// that boundary. Otherwise its leading hex letters may be the final hextet.
	if len(spans) == 0 && end < len(token) {
		scan(lexicalStart, len(token))
	}

	// If the label prevented a maximal run from parsing, check the fixed
	// right-hand window once. Do not invent an isolated :: between two words.
	if len(spans) == 0 && label {
		for _, bounds := range resultIPv6Hex.FindAllStringIndex(token[first+1:], -1) {
			start, end := first+1+bounds[0], first+1+bounds[1]
			candidate := token[start:end]
			// Keep the existing malformed-address interpretations: a full
			// hextet before :::, or nine uncompressed numeric groups, must
			// not become a label merely by cutting at the first colon.
			prefix := token[:first]
			if len(prefix) == 4 && strings.Trim(prefix, hex) == "" && strings.HasPrefix(candidate, "::") {
				continue
			}
			if strings.Trim(prefix, "0123456789") == "" && strings.Trim(candidate, "0123456789:") == "" && !strings.Contains(candidate, "::") {
				continue
			}
			if candidate != "::" {
				add(start, end)
			}
		}
	}

	if len(spans) == 0 {
		return token
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var out strings.Builder
	cursor := 0
	for i := 0; i < len(spans); {
		merged := spans[i]
		i++
		for i < len(spans) && spans[i].start <= merged.end {
			merged.end = max(merged.end, spans[i].end)
			i++
		}
		out.WriteString(token[cursor:merged.start])
		out.WriteString("[omitted]")
		cursor = merged.end
	}
	out.WriteString(token[cursor:])
	return out.String()
}
