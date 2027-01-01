package verification

import "testing"

func TestGoSelectionMiss(t *testing.T) {
	for _, c := range []struct {
		argv []string
		out  string
		want bool
	}{
		{[]string{"go", "test", "-run=^X$", "./..."}, "ok\tfixture\t0.01s [no tests to run]", true},
		{[]string{"/bin/go", "test", "-json", "-run", "X"}, `{"Package":"p","Action":"output","Output":"testing: warning: no tests to run\n"}`, true},
		{[]string{"go", "test", "-run", "X"}, `{"Package":"p","Test":"TestY","Action":"output","Output":"testing: warning: no tests to run\n"}`, false},
		{[]string{"go", "test", "-run", "X"}, "?\tfoo\t[no test files]", false},
		{[]string{"go", "test", "-args", "-run", "X"}, "testing: warning: no tests to run", false},
		{[]string{"echo", "test", "-run=X"}, "testing: warning: no tests to run", false},
	} {
		if goSelectionMiss(c.argv, []byte(c.out)) != c.want {
			t.Errorf("%q %q", c.argv, c.out)
		}
	}
}
