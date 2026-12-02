//go:build !darwin

package platformprobe

import "errors"

func CheckIPCSandbox() error { return errors.New("macOS sandbox probe requires Darwin") }
