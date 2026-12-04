package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRetirementMappingFixture(t *testing.T) {
	path := os.Getenv("ATO_TEST_RETIREMENT_CHECKOUT_FILE")
	if path == "" {
		return
	}
	data, err := mapRetirementFile(path)
	requireNoError(t, err)
	fmt.Println("ready")
	_, err = io.Copy(io.Discard, os.Stdin)
	requireNoError(t, err)
	requireNoError(t, unix.Munmap(data))
}

func init() {
	if len(os.Args) != 2 || os.Args[1] != "--ato-retirement-surviving-thread-fixture" {
		return
	}
	// Package initialization runs on the initial OS thread. SYS_EXIT
	// terminates only that thread, leaving the rest of the process alive.
	if unix.Gettid() != os.Getpid() {
		panic("expected the fixture to start on the process leader")
	}
	go func() {
		if err := holdRetirementSurvivingThread(os.Getenv("ATO_TEST_RETIREMENT_CHECKOUT_FILE")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}()
	_, _, err := unix.Syscall(unix.SYS_EXIT, 0, 0, 0)
	panic(fmt.Sprintf("SYS_EXIT returned: %v", err))
}

func holdRetirementSurvivingThread(path string) error {
	runtime.LockOSThread()
	if path != "" {
		data, err := mapRetirementFile(path)
		if err != nil {
			return err
		}
		defer unix.Munmap(data)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		stat, err := os.ReadFile("/proc/self/stat")
		if err != nil {
			return err
		}
		if end := bytes.LastIndexByte(stat, ')'); end >= 0 && bytes.HasPrefix(stat[end+1:], []byte(" Z ")) {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("expected a zombie process leader")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if path != "" {
		maps, err := os.ReadFile("/proc/self/maps")
		if len(maps) != 0 || err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("expected the leader's maps to disappear: error=%v", err)
		}
		thread := fmt.Sprintf("/proc/self/task/%d/maps", unix.Gettid())
		maps, err = os.ReadFile(thread)
		if err != nil {
			return err
		}
		if !bytes.Contains(maps, []byte(path+"\n")) {
			return fmt.Errorf("the surviving thread does not expose the closed-descriptor mapping")
		}
	}
	fmt.Println("ready")
	_, err := io.Copy(io.Discard, os.Stdin)
	return err
}

func mapRetirementFile(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	data, err := unix.Mmap(int(file.Fd()), 0, 1, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if closeErr := file.Close(); closeErr != nil && err == nil {
		_ = unix.Munmap(data)
		return nil, closeErr
	}
	return data, err
}

func TestRetirementThreadWriterFixture(t *testing.T) {
	path := os.Getenv("ATO_TEST_RETIREMENT_CHECKOUT_FILE")
	if path == "" {
		return
	}
	runtime.LockOSThread()
	if unix.Gettid() != os.Getpid() {
		requireNoError(t, holdRetirementThreadWriter(path))
		return
	}
	// Keep the leader occupied so the writer must run on another thread.
	defer runtime.UnlockOSThread()
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		done <- holdRetirementThreadWriter(path)
	}()
	requireNoError(t, <-done)
}

// The caller stays locked to this thread until it exits with its private table.
func holdRetirementThreadWriter(path string) error {
	if err := unix.Unshare(unix.CLONE_FILES); err != nil {
		// Split the table without closing an open descriptor on kernels or
		// container policies where close_range is the available interface.
		const unusedFD = uint(^uint32(0))
		if rangeErr := unix.CloseRange(unusedFD, unusedFD, unix.CLOSE_RANGE_UNSHARE); rangeErr != nil {
			return fmt.Errorf("make private descriptor table: unshare: %v, close_range: %w", err, rangeErr)
		}
	}
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	thread, err := os.Readlink(fmt.Sprintf("/proc/self/task/%d/fd/%d", unix.Gettid(), fd))
	leader, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil || thread != path || leader == path {
		return fmt.Errorf("expected a writer visible only on a nonleader thread: thread=%q leader=%q error=%v", thread, leader, err)
	}
	fmt.Println("ready")
	_, err = io.Copy(io.Discard, os.Stdin)
	return err
}
