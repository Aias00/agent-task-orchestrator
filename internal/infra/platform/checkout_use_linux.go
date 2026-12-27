package platform

import (
	"bufio"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type checkoutInode struct {
	device uint64
	inode  uint64
}

// Inode matches cover regular files and directories reached through bind
// mounts or names in another mount namespace.
func checkoutInodes(ctx context.Context, path string) (map[checkoutInode]bool, error) {
	inodes := make(map[checkoutInode]bool)
	err := filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink == 0 {
			var stat unix.Stat_t
			if err := unix.Lstat(name, &stat); err != nil {
				return err
			}
			inodes[checkoutInode{stat.Dev, stat.Ino}] = true
		}
		return nil
	})
	return inodes, err
}

func checkoutInUse(ctx context.Context, path string) (bool, error) {
	inodes, err := checkoutInodes(ctx, path)
	if err != nil {
		return false, err
	}
	processes, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	for _, process := range processes {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if _, err := strconv.Atoi(process.Name()); err != nil {
			continue
		}
		dir := filepath.Join("/proc", process.Name())
		if checkoutThreadInUse(ctx, path, inodes, dir) {
			return true, nil
		}
		used, mappingsRead := checkoutMappingInUse(ctx, path, inodes, filepath.Join(dir, "maps"))
		if used {
			return true, nil
		}
		// Threads share mappings, but may have private filesystem state or
		// descriptor tables. An exited leader can also leave an empty maps
		// file while the surviving threads still hold the address space.
		taskDir := filepath.Join(dir, "task")
		threads, _ := os.ReadDir(taskDir) // The process may have exited or be hidden.
		for _, thread := range threads {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if thread.Name() == process.Name() {
				continue
			}
			dir := filepath.Join(taskDir, thread.Name())
			if checkoutThreadInUse(ctx, path, inodes, dir) {
				return true, nil
			}
			if !mappingsRead {
				used, mappingsRead = checkoutMappingInUse(ctx, path, inodes, filepath.Join(dir, "maps"))
				if used {
					return true, nil
				}
			}
		}
	}
	return false, ctx.Err()
}

func checkoutThreadInUse(ctx context.Context, path string, inodes map[checkoutInode]bool, dir string) bool {
	for _, name := range []string{"cwd", "root", "exe"} {
		if checkoutLinkInUse(path, inodes, filepath.Join(dir, name)) {
			return true
		}
	}
	fdDir := filepath.Join(dir, "fd")
	fds, _ := os.ReadDir(fdDir) // The thread may have exited or be hidden.
	for _, fd := range fds {
		if ctx.Err() != nil {
			return false
		}
		if checkoutLinkInUse(path, inodes, filepath.Join(fdDir, fd.Name())) {
			return true
		}
	}
	return false
}

func checkoutLinkInUse(path string, inodes map[checkoutInode]bool, link string) bool {
	target, err := os.Readlink(link)
	if err != nil || !filepath.IsAbs(target) {
		return false
	}
	if insideWorktree(path, strings.TrimSuffix(target, " (deleted)")) {
		return true
	}
	var stat unix.Stat_t
	return unix.Stat(link, &stat) == nil && inodes[checkoutInode{stat.Dev, stat.Ino}]
}

// The second result reports a readable, nonempty address space. An empty
// file or a failed read warrants trying another thread from the same process.
func checkoutMappingInUse(ctx context.Context, path string, inodes map[checkoutInode]bool, maps string) (bool, bool) {
	file, err := os.Open(maps)
	if err != nil {
		return false, false // The process may have exited or be hidden.
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	read := false
	for scanner.Scan() && ctx.Err() == nil {
		read = true
		// procfs emits address, permissions, offset, device, inode, and
		// optionally the path. The path itself can contain spaces.
		line := scanner.Text()
		var fields [5]string
		for i := range fields {
			fields[i], line, _ = strings.Cut(strings.TrimLeft(line, " "), " ")
		}
		inode, err := strconv.ParseUint(fields[4], 10, 64)
		if err != nil || inode == 0 {
			continue
		}
		target := strings.TrimLeft(line, " ")
		if filepath.IsAbs(target) && insideWorktree(path, strings.TrimSuffix(target, " (deleted)")) {
			return true, true
		}
		major, minor, _ := strings.Cut(fields[3], ":")
		majorID, majorErr := strconv.ParseUint(major, 16, 32)
		minorID, minorErr := strconv.ParseUint(minor, 16, 32)
		if majorErr == nil && minorErr == nil && inodes[checkoutInode{unix.Mkdev(uint32(majorID), uint32(minorID)), inode}] {
			return true, true
		}
	}
	return false, read && scanner.Err() == nil
}
