//go:build !darwin

package postgresfixture

import (
	"context"
	"testing"
)

func preflightIPC(_ context.Context) error { return nil }

func trackIPC(_ *testing.T, _ string, _ func()) func() { return func() {} }
