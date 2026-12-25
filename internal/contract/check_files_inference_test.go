package contract

import "testing"

func TestDirectCheckFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"go test", []string{"go", "test"}, "go.mod"},
		{"go test flags", []string{"go", "test", "-race", "./..."}, "go.mod"},
		{"go test absolute binary", []string{"/usr/local/go/bin/go", "test", "./..."}, "go.mod"},
		{"go test with -C flag", []string{"go", "test", "-C", "subdir", "./..."}, ""},
		{"go test with -C option", []string{"go", "test", "-C=subdir", "./..."}, ""},
		{"go test with --C flag", []string{"go", "test", "--C", "subdir", "./..."}, ""},
		{"go test with --C option", []string{"go", "test", "--C=subdir", "./..."}, ""},
		{"go test with -modfile flag", []string{"go", "test", "-modfile", "other.mod", "./..."}, ""},
		{"go test with -modfile option", []string{"go", "test", "-modfile=other.mod", "./..."}, ""},
		{"go test with --modfile flag", []string{"go", "test", "--modfile", "other.mod", "./..."}, ""},
		{"go test with --modfile option", []string{"go", "test", "--modfile=other.mod", "./..."}, ""},
		{"go test with -overlay flag", []string{"go", "test", "-overlay", "overlay.json", "./..."}, ""},
		{"go test with --overlay option", []string{"go", "test", "--overlay=overlay.json", "./..."}, ""},
		{"go test with -args boundary", []string{"go", "test", "./...", "-args", "-modfile", "fixture"}, "go.mod"},
		{"go test with --args boundary", []string{"go", "test", "./...", "--args", "--modfile", "fixture"}, "go.mod"},
		{"go test with -- terminator", []string{"go", "test", "--", "-modfile=other.mod", "./..."}, "go.mod"},
		{"go test with -run consuming -args", []string{"go", "test", "-run", "-args", "-modfile=other.mod", "."}, ""},
		{"go test with -run consuming modfile-like value", []string{"go", "test", "-run", "--modfile=other.mod", "."}, "go.mod"},
		{"go test with bool flag before -modfile", []string{"go", "test", "-v", "-modfile=other.mod", "."}, ""},
		{"go test with three-dash token", []string{"go", "test", "---C=subdir", "./..."}, "go.mod"},
		{"go test with -C before -args boundary", []string{"go", "test", "-C", "subdir", "./...", "-args", "-modfile", "fixture"}, ""},
		{"go -C test", []string{"go", "-C", "subdir", "test", "./..."}, ""},
		{"go non-test subcommand", []string{"go", "build", "./..."}, ""},
		{"go test prefix is not a subcommand", []string{"go", "testx", "./..."}, ""},
		{"go alone", []string{"go"}, ""},
		{"npm test", []string{"npm", "test"}, "package.json"},
		{"npm run test", []string{"npm", "run", "test"}, "package.json"},
		{"interpreter script", []string{"sh", "scripts/check.sh"}, "scripts/check.sh"},
		{"literal relative executable", []string{"./scripts/check.sh"}, "scripts/check.sh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := directCheckFile(tc.argv); got != tc.want {
				t.Fatalf("directCheckFile(%v) = %q, want %q", tc.argv, got, tc.want)
			}
		})
	}
}
