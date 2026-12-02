//go:build darwin && !cgo

package platformprobe

import "errors"

func CheckIPCSandbox() error {
	return errors.New("macOS ipc-sysv-shm preflight requires cgo; initdb was not started")
}
