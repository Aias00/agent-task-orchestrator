package task

import (
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"strings"
	"testing"
)

func TestResultDisplaySafety(t *testing.T) {
	for _, s := range []string{"token=abc", "read /private/file", "go test ./...", "https://host", "C:\\private", "password: abc"} {
		if ResultText(s) == s {
			t.Errorf("unsafe text accepted: %q", s)
		}
	}
	for _, s := range []string{"../escape", "/absolute", "a/../b", "a\\b", "a\nfile", "secret.txt"} {
		if ResultPath(s) {
			t.Errorf("unsafe path accepted: %q", s)
		}
	}
	if ResultText("完成界面与测试。") == "" || !ResultPath("web/workbench/src/result.tsx") {
		t.Fatal("safe evidence rejected")
	}
}

func TestResultProse(t *testing.T) {
	for _, s := range []string{"Updated src/example.go and added startup instructions.", "**完成**：`src/main.go`，普通 token 文本"} {
		if ResultText(s) != s {
			t.Fatalf("lost prose: %s", ResultText(s))
		}
	}
	if got := ResultText("修复了 10.23.45.67 的连接"); got == "" || got == "修复了 10.23.45.67 的连接" {
		t.Fatal(got)
	}
}

func TestResultCommandAndPrivateFragments(t *testing.T) {
	for _, input := range []string{
		"git status --short", "Ran git diff --stat", "git -C repo log -1", "git fsck",
		"git rerere status", "git hook run pre-commit", "git p4 sync", "git stage file.go",
		"git history reword HEAD", "git history split HEAD", "git replay --onto=main HEAD",
		"git instaweb", "git cvsimport example", "git archimport example",
		"Run `git rev-parse HEAD`", "GIT CHECKOUT main", "git\tshow HEAD",
		"go test ./...", "npm run build", "curl -fsS example.test",
		"token=synthetic", "Authorization: Bearer synthetic-test",
		"read /private/synthetic.txt", "read C:\\synthetic\\file.txt",
	} {
		if got := ResultText(input); got != "" && !strings.Contains(got, "[omitted]") {
			t.Errorf("unsafe text %q preserved as %q", input, got)
		}
	}
	for _, file := range []string{"internal/git/file.go", "tools/npm/index.js", "docs/go/test.md", "文档/示例.md"} {
		if !ResultPath(file) {
			t.Errorf("relative path rejected: %q", file)
		}
	}
	for _, file := range []string{"../escape", "/private/synthetic", "dir/token=synthetic", "dir/192.0.2.1/log", "dir/host.local/log"} {
		if ResultPath(file) {
			t.Errorf("unsafe path accepted: %q", file)
		}
	}
}

func TestResultQuotedPathsAndKeyBlock(t *testing.T) {
	for _, s := range []string{"路径：`/private/synthetic/file` 完成", "Path: \"/private/synthetic/file\"", "路径：/private/synthetic/file", "ok\n-----BEGIN PRIVATE KEY-----\nsynthetic-body\n-----END PRIVATE KEY-----\ndone"} {
		got := ResultText(s)
		if strings.Contains(got, "/private/") || strings.Contains(got, "synthetic-body") {
			t.Fatalf("leaked: %q", got)
		}
	}
}

func TestResultStageBudget(t *testing.T) {
	r := ports.ExecutionResult{Summary: "Work done", Risks: make([]string, 20), Files: make([]string, 100)}
	for i := range r.Risks {
		r.Risks[i] = strings.Repeat("<&", 2000)
	}
	for i := range r.Files {
		r.Files[i] = strings.Repeat("a", 240)
	}
	raw := []byte(`{"run_id":"run","stage_id":"verify","turn":2,"steps":[]}`)
	got := WithExecutionResult(raw, r)
	if len(got) > 64<<10 {
		t.Fatal("oversized stage")
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(got, &fields)
	var result ports.ExecutionResult
	_ = json.Unmarshal(fields["execution_result"], &result)
	if result.RisksOmitted == 0 || string(fields["stage_id"]) != `"verify"` {
		t.Fatal("missing truncation or changed stage")
	}
}

func TestResultCompressedIPv6(t *testing.T) {
	for _, address := range []string{"fd12:3456::", "::1", "fd00::1234", "::ffff:192.0.2.1", "fe80::1%synthetic"} {
		got := ResultText("连接 " + address + " 成功；完成界面修复")
		if strings.Contains(got, address) || !strings.Contains(got, "完成界面修复") {
			t.Fatalf("address %q: %q", address, got)
		}
	}
}

func TestResultIPv6Punctuation(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"period", "Connected to fd00::1234.", "Connected to [omitted]."},
		{"ellipsis", "Connected to fd00::1234... Done.", "Connected to [omitted]... Done."},
		{"compressed tail", "连接 fd12:3456::. 成功", "连接 [omitted]. 成功"},
		{"embedded IPv4", "Address ::ffff:192.0.2.1.", "Address [omitted]."},
		{"zone", "Connected to fe80::1%synthetic.", "Connected to [omitted]."},
		{"brackets", "([fd00::1234]), done.", "([[omitted]]), done."},
		{"quotes", "\"fd00::1234\" and `::1`", "\"[omitted]\" and `[omitted]`"},
		{"label", "Address:fd00::1234.", "Address:[omitted]."},
		{"suffix", "fd00::1234: done", "[omitted]: done"},
		{"Chinese punctuation", "地址：fd00::1234。完成", "地址：[omitted]。完成"},
		{"multiple", "fd00::1, fd00::2... [::1]", "[omitted], [omitted]... [[omitted]]"},
		{"IPv4", "Connected to 192.0.2.1.", "Connected to [omitted]."},
		{"label and suffix", "Address:fd00::1234:done.", "Address:[omitted]:done."},
		{"bracket port", "[fd00::1234]:443.", "[[omitted]]:443."},
		{"Unicode ellipsis", "fd00::1234… 完成", "[omitted]… 完成"},
		{"zone ellipsis", "fe80::1%synthetic-1... done", "[omitted]... done"},
		{"relative paths", "Updated src/example.go and docs/v1.2.3.md.", "Updated src/example.go and docs/v1.2.3.md."},
		{"ordinary", "Updated src/example.go... Status:done; version 1.2.3.", "Updated src/example.go... Status:done; version 1.2.3."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResultText(tc.input); got != tc.want {
				t.Errorf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestResultIPv6AdjacentBoundaries(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"Test ...fd00::1234.", "Test ...[omitted]."},
		{"Test ...::1.", "Test ...[omitted]."},
		{"Test ...fd12:3456::.", "Test ...[omitted]."},
		{"Test ...::ffff:192.0.2.1.", "Test ...[omitted]."},
		{"IP fe80::1%synthetic: retry", "IP [omitted]: retry"},
		{"_fd00::1_", "_[omitted]_"},
		{"fd00::1-fd00::2", "[omitted]-[omitted]"},
		{"fd00::1...Done", "[omitted]...Done"},
		{"fe80::1%synthetic-1: retry", "[omitted]: retry"},
		{"src/example.go...Done; Status:done", "src/example.go...Done; Status:done"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if got := ResultText(tc.input); got != tc.want {
				t.Errorf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestResultIPv6BoundaryCombinations(t *testing.T) {
	addresses := []string{"fd00::1234", "::1", "fd12:3456::", "::ffff:192.0.2.1", "fe80::1%synthetic", "fe80::1%synthetic-1"}
	prefixes := []string{"", ".", "...", "IP:", "(", "`"}
	suffixes := []string{".", "...Done", ": retry", "。"}
	for _, address := range addresses {
		for _, prefix := range prefixes {
			for _, suffix := range suffixes {
				input := "Test " + prefix + address + suffix
				want := "Test " + prefix + "[omitted]" + suffix
				t.Run(input, func(t *testing.T) {
					if got := ResultText(input); got != want {
						t.Errorf("got %q; want %q", got, want)
					}
				})
			}
		}
	}
}

func TestResultIPv6AdjacentProse(t *testing.T) {
	addresses := []string{"fd00::1", "::1", "fd00::1234", "fd12:3456::", "2001:db8:2::1", "::ffff:192.0.2.1"}
	for _, address := range addresses {
		for _, sides := range []struct{ before, after string }{{"", "ready"}, {"ready", ""}, {"ready", "ready"}} {
			for _, punctuation := range []string{"", "."} {
				input := "IP " + sides.before + address + sides.after + punctuation
				want := "IP " + sides.before + "[omitted]" + sides.after + punctuation
				t.Run(input, func(t *testing.T) {
					if got := ResultText(input); got != want {
						t.Errorf("got %q; want %q", got, want)
					}
				})
			}
		}
	}
	for _, text := range []string{"Status:ready; src/ready.go", "IP fd00:::1ready", "IP 1:2:3:4:5:6:7:8:9ready"} {
		if got := ResultText(text); got != text {
			t.Errorf("non-address changed: %q => %q", text, got)
		}
	}
}

func TestResultIPv6LabelAndHextetAmbiguity(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"Node:fd00::1.", "Node:[omitted]."},
		{"Source:fd00::1234.", "Source:[omitted]."},
		{"IP 2001:db8::1:abcdready", "IP [omitted]ready"},
		{"IP fd00::1:done", "IP [omitted]:done"},
		{"IP fd00::1:ready", "IP [omitted]:ready"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if got := ResultText(tc.input); got != tc.want {
				t.Errorf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestResultIPv6UnextendableSuffix(t *testing.T) {
	full := "2001:db8:0:0:0:0:0:1"
	for _, prefix := range []string{"IP ", "Node:"} {
		for _, suffix := range []string{"deadline", "deadbeef", "404", "done", "ready"} {
			input := prefix + full + ":" + suffix + "."
			want := prefix + "[omitted]:" + suffix + "."
			// Bare :404 also completes a legal right-hand eight-group
			// address. Unlike [address]:404, both overlapping spans must hide.
			if prefix == "IP " && suffix == "404" {
				want = prefix + "[omitted]."
			}
			t.Run(input, func(t *testing.T) {
				if got := ResultText(input); got != want {
					t.Errorf("got %q; want %q", got, want)
				}
			})
		}
	}
	// Both lengths are legal here. Conservatively hide the longer address,
	// regardless of which English word the remaining letters could form.
	for _, tc := range []struct{ input, want string }{
		{"IP fd00::1:deadline.", "IP [omitted]line."},
		{"Node:fd00::1:deadline.", "Node:[omitted]line."},
		{"IP fd00::1:abcdready.", "IP [omitted]ready."},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if got := ResultText(tc.input); got != tc.want {
				t.Errorf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestResultIPv6DigitLabels(t *testing.T) {
	for _, label := range []string{"IPv6:", "IP6:", "node1:"} {
		for _, address := range []string{"2001:db8:0:0:0:0:0:1", "::ffff:192.0.2.1"} {
			input := label + address + "."
			want := label + "[omitted]."
			t.Run(input, func(t *testing.T) {
				if got := ResultText(input); got != want {
					t.Errorf("got %q; want %q", got, want)
				}
			})
		}
	}
	// These have a legal maximal address beginning in the apparent label.
	// Confidentiality wins over retaining that ambiguous label suffix.
	for _, tc := range []struct{ input, want string }{
		{"IPv6:fd00::1.", "IPv[omitted]."},
		{"IP6:fd00::1.", "IP[omitted]."},
		{"node1:fd00::1.", "no[omitted]."},
		{"ready2001:db8:2::1.", "ready[omitted]."},
		// Both left and right eight-group addresses are legal; hide the union.
		{"2001:db8:0:0:0:0:0:1:404.", "[omitted]."},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if got := ResultText(tc.input); got != tc.want {
				t.Errorf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestResultIPv6HexLabelsAndRepeatedFiltering(t *testing.T) {
	for _, label := range []string{"B", "DC", "db", "Node", "IPv6"} {
		for _, ending := range []string{"1abc", "1", "1234"} {
			for _, suffix := range []string{"", ":done", ":404"} {
				input := label + ":fd00:0:0:0:0:0:0:" + ending + suffix + "."
				want := label + ":[omitted]" + suffix + "."
				// Without an explicit suffix, hexadecimal labels also form a valid
				// overlapping left address. Hide the union, including the apparent label.
				if suffix == "" && (label == "B" || label == "DC" || label == "db") {
					want = "[omitted]."
				}
				t.Run(input, func(t *testing.T) {
					got := ResultText(input)
					if got != want {
						t.Errorf("got %q; want %q", got, want)
					}
					if twice := ResultText(got); twice != got {
						t.Errorf("second filtering changed %q to %q", got, twice)
					}
				})
			}
		}
	}
}

func TestResultIPv6NumericLabelsAndExplicitPorts(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"1:fd00:abcd:b:0:0:0:0:1abc.", "[omitted]."},
		{"1:fd00:abcd:b:0:0:0:0:1abc:done.", "1:[omitted]:done."},
		{"1:fd00:abcd:b:0:0:0:0:1.", "[omitted]."},
		{"1:fd00:abcd:b:0:0:0:0:1:ready.", "1:[omitted]:ready."},
		{"[2001:db8:0:0:0:0:0:1]:443.", "[[omitted]]:443."},
		{"[fd00::1]:443.", "[[omitted]]:443."},
		{"[::]:443.", "[[omitted]]:443."},
		{"1:[fd00::1]:443.", "1:[[omitted]]:443."},
		{"Status:ready; src/example.go", "Status:ready; src/example.go"},
		// :: followed by colon punctuation is a legal interpretation.
		{"IP ::: retry", "IP [omitted]: retry"},
		{"gggg:::hhhh.", "gggg:::hhhh."},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got := ResultText(tc.input)
			if got != tc.want {
				t.Errorf("got %q; want %q", got, tc.want)
			}
			for i := 0; i < 3; i++ {
				if next := ResultText(got); next != got {
					t.Errorf("filter changed %q to %q", got, next)
					got = next
				}
			}
		})
	}
}

func TestResultIPv6AdjacentProseWithSuffix(t *testing.T) {
	for _, prefix := range []string{"ready", "text", "ok"} {
		for _, address := range []string{"fd00:abcd::1", "2001:db8:2::1", "fd12:3456::", "fd00::1", "2001:db8:3:4:5:6:7:8"} {
			for _, suffix := range []string{":done.", ":ready.", ":404.", ": retry", ":deadline.", ":deadbeef.", ":error.", ":ok.", ".", ":completed."} {
				input := "IP " + prefix + address + suffix
				t.Run(input, func(t *testing.T) {
					got := ResultText(input)
					if !strings.HasPrefix(got, "IP "+prefix+"[omitted]") {
						t.Errorf("address prefix remains: %q", got)
					}
					for i := 0; i < 3; i++ {
						if next := ResultText(got); next != got {
							t.Errorf("filter changed %q to %q", got, next)
							got = next
						}
					}
				})
			}
		}
	}
	// The short English suffix is retained at the end, not inside a truncated
	// address interpretation. This also checks the original reported boundary.
	for _, suffix := range []string{":done.", ":ready."} {
		input := "IP readyfd00:abcd::1" + suffix
		if got, want := ResultText(input), "IP ready[omitted]"+suffix; got != want {
			t.Errorf("got %q; want %q", got, want)
		}
	}
}

func TestResultIPv6AlphabeticTailNeedsFullScan(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"IP 2001:db8:3:4:5:6:7:aready.", "IP [omitted]ready."},
		{"IP ready2001:db8:3:4:5:6:7:aready.", "IP ready[omitted]ready."},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got := ResultText(tc.input)
			if got != tc.want {
				t.Errorf("got %q; want %q", got, tc.want)
			}
			for i := 0; i < 3; i++ {
				if next := ResultText(got); next != got {
					t.Errorf("filter changed %q to %q", got, next)
					got = next
				}
			}
		})
	}
}

func TestResultIPv6LabelsWithAdjacentRightProse(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"IP Status:fd00::1ready.", "IP Status:[omitted]ready."},
		{"IP IPv6:2001:db8:3:4:5:6:7:8ready.", "IP IPv6:[omitted]ready."},
		{"IP Node:fd12:abcd:4:5:6:7:8:1abcword.", "IP Node:[omitted]word."},
		{"IP IP6:::1ready.", "IP IP6:[omitted]ready."},
		{"IP B:fd00:0:0:0:0:0:0:1ready:done.", "IP B:[omitted]ready:done."},
		{"IP DC:fd00:0:0:0:0:0:0:1ready:done.", "IP DC:[omitted]ready:done."},
		{"IP 1:fd00:0:0:0:0:0:0:1ready:done.", "IP 1:[omitted]ready:done."},
		{"IP gggg:::hhhh.", "IP gggg:::hhhh."},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got := ResultText(tc.input)
			if got != tc.want {
				t.Errorf("got %q; want %q", got, tc.want)
			}
			for i := 0; i < 3; i++ {
				if next := ResultText(got); next != got {
					t.Errorf("filter changed %q to %q", got, next)
					got = next
				}
			}
		})
	}
}

func TestResultIPv6ZoneIsNotShortProse(t *testing.T) {
	for _, prefix := range []string{"", "ready"} {
		for _, tail := range []string{"a", "ab", "abc", "abcd", "1"} {
			for _, zone := range []string{"synthetic", "synthetic-1", "synthetic_1"} {
				for _, ending := range []struct{ input, want string }{
					{".", "."}, {" ready.", " ready."}, {": retry", ": retry"}, {":done.", ":done."},
					// Adjacent zone characters are part of the legal zone, not separable prose.
					{"ready.", "."},
				} {
					input := "IP " + prefix + "fe80::1:" + tail + "%" + zone + ending.input
					want := "IP " + prefix + "[omitted]" + ending.want
					t.Run(input, func(t *testing.T) {
						got := ResultText(input)
						if got != want {
							t.Errorf("got %q; want %q", got, want)
						}
						for i := 0; i < 3; i++ {
							if next := ResultText(got); next != got {
								t.Errorf("filter changed %q to %q", got, next)
								got = next
							}
						}
					})
				}
			}
		}
	}
}
