package postgresfixture

import "context"

// CheckIPC checks admission before starting a disposable database.
func CheckIPC(ctx context.Context) error { return preflightIPC(ctx) }
