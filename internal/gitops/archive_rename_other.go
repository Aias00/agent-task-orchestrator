//go:build !darwin && !linux

package gitops

import "golang.org/x/sys/unix"

func renameArchive(from int, name string, to int, target string) error {
	return unix.ENOTSUP
}
