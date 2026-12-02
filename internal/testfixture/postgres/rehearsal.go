package postgresfixture

import (
	"context"
	"log"
)

// CheckIPC checks admission before starting a disposable database.
func CheckIPC(ctx context.Context) error { return preflightIPC(ctx) }

// TrackData creates PGDATA and records kernel state before initdb. The caller
// observes postmaster.pid after startup and before shutdown and finalizes once
// the owned process exits. Ambiguous segments and PGDATA are left for inspection.
func TrackData(ctx context.Context, data string) (observe func() error, finish func(context.Context) error, err error) {
	state, err := beginRehearsal(ctx, data)
	if err != nil {
		return nil, nil, err
	}
	return state.observe, func(ctx context.Context) error { return state.finish(ctx, log.Printf) }, nil
}
