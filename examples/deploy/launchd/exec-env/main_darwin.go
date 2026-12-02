//go:build darwin && cgo

// The system LaunchDaemon reads its private environment before dropping privileges
// and replacing itself with the configured service.
package main

// #include <stdlib.h>
// #include <unistd.h>
import "C"

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"
)

func loadEnv(path string) error {
	return loadEnvForOwner(path, 0)
}

func loadEnvForOwner(path string, ownerUID uint32) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Sys().(*syscall.Stat_t).Uid != ownerUID {
		return errors.New("environment must be a root-owned regular file with private permissions")
	}
	const limit = 256 << 10
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if len(b) > limit || !utf8.Valid(b) {
		return errors.New("invalid environment file size or encoding")
	}
	keyPattern := regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	for i, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !keyPattern.MatchString(key) {
			return fmt.Errorf("invalid environment key at line %d", i+1)
		}
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[0] == value[len(value)-1] {
			value = value[1 : len(value)-1]
		}
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("invalid environment value at line %d", i+1)
		}
	}
	return nil
}

func launch() error {
	name := flag.String("user", "", "service account")
	group := flag.String("group", "", "service group")
	dir := flag.String("workdir", "", "absolute working directory")
	env := flag.String("env-file", "", "private environment file")
	flag.Parse()
	cmd := flag.Args()
	if len(cmd) == 0 || !filepath.IsAbs(cmd[0]) || !filepath.IsAbs(*dir) || !filepath.IsAbs(*env) {
		return errors.New("expected absolute command, working directory and environment file paths")
	}
	if os.Geteuid() != 0 {
		return errors.New("system LaunchDaemon must start as root")
	}
	account, err := user.Lookup(*name)
	if err != nil {
		return err
	}
	serviceGroup, err := user.LookupGroup(*group)
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil || uid <= 0 {
		return errors.New("invalid service UID")
	}
	gid, err := strconv.Atoi(serviceGroup.Gid)
	if err != nil || gid <= 0 {
		return errors.New("invalid service GID")
	}
	if err := loadEnv(*env); err != nil {
		return err
	}
	syscall.Umask(0077)
	username := C.CString(account.Username)
	result, err := C.initgroups(username, C.int(gid))
	C.free(unsafe.Pointer(username))
	if result != 0 {
		return fmt.Errorf("initgroups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return err
	}
	if err := syscall.Setuid(uid); err != nil {
		return err
	}
	if os.Getuid() != uid || os.Geteuid() != uid || os.Getgid() != gid || os.Getegid() != gid {
		return errors.New("failed to drop service privileges")
	}
	if err := os.Chdir(*dir); err != nil {
		return err
	}
	return syscall.Exec(cmd[0], cmd, os.Environ())
}

func main() {
	if err := launch(); err != nil {
		fmt.Fprintln(os.Stderr, "launchd-exec-env:", err)
		os.Exit(1)
	}
}
