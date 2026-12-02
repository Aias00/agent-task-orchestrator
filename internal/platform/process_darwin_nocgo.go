//go:build darwin && !cgo

package platform

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

func readProcess(int) (processInfo, error) { return processInfo{}, ErrProcessUnknown }
func groupCandidates(int) ([]int, error)   { return nil, ErrProcessUnknown }

func signalExact(ports.ProcessIdentity, int, unix.Signal) error { return ErrProcessUnknown }

func processArguments(int) ([]string, error) { return nil, ErrProcessUnknown }
