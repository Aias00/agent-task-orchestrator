//go:build darwin && !cgo

package postgresfixture

import "errors"

func checkIPCSandbox() error {
	return errors.New("macOS ipc-sysv-shm preflight requires cgo; initdb was not started")
}
