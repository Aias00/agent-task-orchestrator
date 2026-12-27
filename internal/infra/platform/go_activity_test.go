package platform

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestGoTestKind(t *testing.T) {
	fullRace := ports.GoTestFullRace
	focused := ports.GoTestFocused
	for _, tc := range []struct {
		name string
		args []string
		want ports.GoTestKind
	}{
		{"vet separate", []string{"test", "-vet", "off", "-race", "./..."}, fullRace},
		{"vet assigned", []string{"test", "-vet=off", "-race", "./..."}, fullRace},
		{"count assigned", []string{"test", "-count=1", "-race", "./..."}, fullRace},
		{"count separate", []string{"test", "-count", "1", "-race", "./..."}, fullRace},
		{"count zero assigned", []string{"test", "-count=0", "-race", "./..."}, focused},
		{"count zero separate", []string{"test", "-count", "0", "-race", "./..."}, focused},
		{"run", []string{"test", "-run", "TestX", "-race", "./..."}, focused},
		{"skip", []string{"test", "-skip", "TestX", "-race", "./..."}, focused},
		{"short", []string{"test", "-short", "-race", "./..."}, focused},
		{"bench", []string{"test", "-bench=.", "-race", "./..."}, focused},
		{"list", []string{"test", "-list", ".", "-race", "./..."}, ""},
		{"compile", []string{"test", "-c", "-race", "./..."}, ""},
		{"compile disabled", []string{"test", "-c=false", "-race", "./..."}, focused},
		{"working directory before test", []string{"-C", ".", "test", "-race", "./..."}, fullRace},
		{"working directory after test", []string{"test", "-C=.", "-race", "./..."}, fullRace},
		{"non-leading working directory flag", []string{"test", "-race", "-C", "sub", "./..."}, focused},
		{"tags", []string{"test", "-tags", "foo", "-race", "./..."}, fullRace},
		{"terminator", []string{"test", "-race", "./...", "--", "-v"}, focused},
		{"test arguments", []string{"test", "-race", "./...", "-args", "-v"}, focused},
		{"missing value", []string{"test", "-race", "./...", "-vet"}, focused},
		{"unknown flag", []string{"test", "-race", "./...", "-custom=true"}, focused},
		{"unknown test flag", []string{"test", "-race", "./...", "-test.vet=off"}, focused},
		{"prefixed test flags", []string{"test", "-race", "./...", "-test.count", "1", "-test.v"}, fullRace},
		{"mixed packages", []string{"test", "-race", "./...", "./other"}, focused},
		{"named package", []string{"test", "-race", "list"}, focused},
		{"boolean flags", []string{"test", "-race", "./...", "-json", "-v", "-failfast", "-cover", "-x", "-n=false"}, fullRace},
		{"invalid boolean value", []string{"test", "-x=invalid", "-race", "./..."}, focused},
		{"empty boolean value", []string{"test", "-x=", "-race", "./..."}, focused},
		{"modcacherw bare", []string{"test", "-modcacherw", "-race", "./..."}, fullRace},
		{"modcacherw assigned", []string{"test", "-modcacherw=false", "-race", "./..."}, fullRace},
		{"buildvcs auto", []string{"test", "-buildvcs=auto", "-race", "./..."}, fullRace},
		{"buildvcs empty", []string{"test", "-buildvcs=", "-race", "./..."}, fullRace},
		{"buildvcs invalid", []string{"test", "-buildvcs=invalid", "-race", "./..."}, focused},
		{"verbose test2json", []string{"test", "-test.v=test2json", "-race", "./..."}, fullRace},
		{"verbose invalid", []string{"test", "-v=invalid", "-race", "./..."}, focused},
		{"dry run", []string{"test", "-race", "./...", "-n"}, focused},
		{"other command", []string{"build", "-race", "./..."}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argv := append([]string{"go"}, tc.args...)
			if got := goTestKind(argv, true); got != tc.want {
				t.Errorf("goTestKind(%q, true) = %q, want %q", argv, got, tc.want)
			}
			if got := isFullRace(argv); got != (tc.want == fullRace) {
				t.Errorf("isFullRace(%q) = %t, want %t", argv, got, tc.want == fullRace)
			}
			want := tc.want
			if want == fullRace {
				want = focused
			}
			if got := goTestKind(argv, false); got != want {
				t.Errorf("goTestKind(%q, false) = %q, want %q", argv, got, want)
			}
		})
	}
}

func TestGoTestKindUsesEffectiveProcessDirectory(t *testing.T) {
	for _, argv := range [][]string{
		{"go", "-C", "checkout", "test", "-race", "./..."},
		{"go", "test", "-C=checkout", "-race", "./..."},
	} {
		if isFullRace(argv) {
			t.Fatalf("argv alone implies root coverage for %q", argv)
		}
		if got := goTestKind(argv, true); got != ports.GoTestFullRace {
			t.Errorf("argv %q with verified root cwd = %s", argv, got)
		}
		if got := goTestKind(argv, false); got != ports.GoTestFocused {
			t.Errorf("argv %q with verified subdirectory cwd = %s", argv, got)
		}
	}
}

func TestGoTestKindValueFlags(t *testing.T) {
	for _, tc := range []struct {
		flag  string
		value string
	}{
		{"-timeout", "5m"}, {"-p", "2"}, {"-parallel", "4"}, {"-gcflags", "all=-N -l"}, {"-ldflags", "-s"},
		{"-mod", "readonly"}, {"-modfile", "check.mod"}, {"-shuffle", "off"}, {"-tags", "custom"}, {"-vet", "off"},
		{"-covermode", "atomic"}, {"-coverpkg", "./..."}, {"-coverprofile", "cover.out"}, {"-cpu", "1,2"},
		{"-outputdir", "results"}, {"-asmflags", "-S"}, {"-buildmode", "default"}, {"-compiler", "gc"},
		{"-overlay", "overlay.json"}, {"-pkgdir", "pkg"}, {"-toolexec", "wrapper"}, {"-exec", "wrapper"},
		{"-o", "pkg.test"}, {"-benchtime", "1s"}, {"-blockprofile", "block.out"}, {"-blockprofilerate", "1"},
		{"-cpuprofile", "cpu.out"}, {"-memprofile", "mem.out"}, {"-memprofilerate", "1"},
		{"-mutexprofile", "mutex.out"}, {"-mutexprofilefraction", "1"}, {"-trace", "trace.out"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			for _, args := range [][]string{{tc.flag, tc.value}, {tc.flag + "=" + tc.value}} {
				argv := append([]string{"go", "test", "-race", "./..."}, args...)
				if got := goTestKind(argv, true); got != ports.GoTestFullRace {
					t.Errorf("goTestKind(%q, true) = %q, want %q", argv, got, ports.GoTestFullRace)
				}
			}
			argv := []string{"go", "test", "-race", tc.flag, "./..."}
			if got := goTestKind(argv, true); got != ports.GoTestFocused {
				t.Errorf("goTestKind(%q, true) = %q, want %q", argv, got, ports.GoTestFocused)
			}
		})
	}
}

func TestDarwinProcessArgumentsWithLargeEnvironment(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("KERN_PROCARGS2 is specific to Darwin")
	}
	requireActivityProcessReader(t)
	// Extend argv past both old buffer sizes so a short read cannot return
	// every argument even if the kernel returns a truncated buffer.
	cmd := exec.Command("/bin/sh", "-c", "IFS= read -r ignored", "activity-fixture",
		"", strings.Repeat("a", 40<<10), strings.Repeat("b", 40<<10), "tail")
	cmd.Env = []string{"ATO_FIXTURE_LARGE_ENV=" + strings.Repeat("e", 96<<10)}
	startActivityFixture(t, cmd)
	args, err := processArguments(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("read Darwin process arguments: %v", err)
	}
	if !slices.Equal(args, cmd.Args) {
		t.Fatalf("read %d arguments, want %d with identical contents", len(args), len(cmd.Args))
	}
}

func requireActivityProcessReader(t *testing.T) {
	t.Helper()
	if _, err := readProcess(os.Getpid()); runtime.GOOS == "darwin" && err == ErrProcessUnknown {
		t.Skip("Darwin process inspection requires cgo")
	}
}

func startActivityFixture(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	cmd.SysProcAttr = newGroup(false)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		cmd.Process.Kill()
		cmd.Wait()
	})
}
