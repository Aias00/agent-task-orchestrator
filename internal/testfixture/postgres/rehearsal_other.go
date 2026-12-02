//go:build !linux && !darwin

package postgresfixture

import (
	"context"
	"errors"
)

func beginRehearsal(context.Context, string) (*ipcCleanup, error) {
	return nil, errors.New("PostgreSQL rehearsal requires Linux or macOS")
}
