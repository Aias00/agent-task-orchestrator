//go:build !darwin

package postgresfixture

import "testing"

func trackIPC(_ *testing.T, _ string, _ func()) func() { return func() {} }
