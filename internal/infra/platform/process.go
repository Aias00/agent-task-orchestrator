package platform

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

var ErrProcessUnknown = errors.New("process identity or cleanup could not be verified")

// Inspector reads process birth and group membership from the current host.
type Inspector struct{}

var _ ports.ProcessInspector = Inspector{}

type processInfo struct {
	pgid, parent int
	zombie       bool
	stamp        string
}

func (i processInfo) identity(pid int) ports.ProcessIdentity {
	return ports.ProcessIdentity{PID: pid, Birth: fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%s", pid, i.stamp))))}
}

func (Inspector) Identify(ctx context.Context, pid int) (ports.ProcessIdentity, error) {
	if err := ctx.Err(); err != nil {
		return ports.ProcessIdentity{}, err
	}
	if pid <= 0 {
		return ports.ProcessIdentity{}, ErrProcessUnknown
	}
	info, err := readProcess(pid)
	if err != nil {
		return ports.ProcessIdentity{}, err
	}
	return info.identity(pid), nil
}

func missing(err error) bool { return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) }

func (Inspector) Inspect(ctx context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	out := ports.ProcessObservation{Identity: id, Disposition: ports.ProcessUnknown}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if id.PID <= 0 || id.Birth == "" {
		return out, ErrProcessUnknown
	}
	info, err := readProcess(id.PID)
	if err != nil {
		if errors.Is(unix.Kill(id.PID, 0), unix.ESRCH) {
			out.Disposition = ports.ProcessAbsent
			return out, nil
		}
		return out, errors.Join(ErrProcessUnknown, err)
	}
	out.GroupID, out.ParentPID, out.Zombie = &info.pgid, &info.parent, info.zombie
	switch {
	case info.identity(id.PID) != id:
		out.Disposition = ports.ProcessOther
	case info.zombie:
		out.Disposition = ports.ProcessExited
	default:
		out.Disposition = ports.ProcessLive
	}
	return out, nil
}

func (Inspector) Members(ctx context.Context, group int) ([]ports.ProcessIdentity, error) {
	if group <= 1 {
		return nil, ErrProcessUnknown
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Darwin can return ESRCH for an existing group whose members cannot be
	// signaled. Its libproc enumeration, rather than kill(0), proves absence.
	var probe error
	if runtime.GOOS == "linux" {
		probe = unix.Kill(-group, 0)
		if errors.Is(probe, unix.ESRCH) {
			return []ports.ProcessIdentity{}, nil
		}
		if probe != nil && !errors.Is(probe, unix.EPERM) {
			return nil, errors.Join(ErrProcessUnknown, probe)
		}
	}
	candidates, err := groupCandidates(group)
	if err != nil {
		return nil, err
	}
	members := make([]ports.ProcessIdentity, 0)
	sawZombie := false
	for _, pid := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pgid, err := unix.Getpgid(pid)
		if missing(err) {
			if info, err := readProcess(pid); err == nil && info.pgid == group && info.zombie {
				sawZombie = true
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if pgid != group {
			continue
		}
		info, err := readProcess(pid)
		if err != nil {
			current, pgerr := unix.Getpgid(pid)
			if missing(pgerr) || (pgerr == nil && current != group) {
				continue
			}
			return nil, errors.Join(ErrProcessUnknown, err, pgerr)
		}
		if info.pgid != group {
			continue
		}
		if info.zombie {
			sawZombie = true
			continue
		}
		members = append(members, info.identity(pid))
	}
	if runtime.GOOS == "linux" && len(members) == 0 && (!sawZombie || probe != nil) {
		if !errors.Is(unix.Kill(-group, 0), unix.ESRCH) {
			return nil, ErrProcessUnknown
		}
	}
	sort.Slice(members, func(a, b int) bool { return members[a].PID < members[b].PID })
	return members, nil
}

// StopOwnedGroup safely stops an externally recorded group. A kernel-bound
// identity is used for each member because the original Wait owner may be gone.
func (p Inspector) StopOwnedGroup(ctx context.Context, group ports.ProcessGroup, grace time.Duration) (ports.ProcessDisposition, error) {
	return p.stopGroup(ctx, group, grace, false, nil)
}

func (p Inspector) stopGroup(ctx context.Context, group ports.ProcessGroup, grace time.Duration, waitOwned bool, reused *bool) (ports.ProcessDisposition, error) {
	if group.PGID <= 1 || group.Leader.PID != group.PGID || group.Leader.Birth == "" || group.PGID == unix.Getpgrp() {
		return ports.ProcessUnknown, ErrProcessUnknown
	}
	if grace <= 0 {
		grace = 600 * time.Millisecond
	}
	witnesses := append([]ports.ProcessIdentity{group.Leader}, group.Witnesses...)
	matches := func(obs ports.ProcessObservation) bool {
		return (obs.Disposition == ports.ProcessLive || obs.Disposition == ports.ProcessExited) && obs.GroupID != nil && *obs.GroupID == group.PGID
	}
	check := func() ([]ports.ProcessIdentity, bool, error) {
		for attempt := 0; ; attempt++ {
			leader, err := p.Inspect(ctx, group.Leader)
			if err != nil {
				return nil, false, err
			}
			if reused != nil && leader.Disposition == ports.ProcessOther {
				*reused = true
			}
			var anchor ports.ProcessIdentity
			if matches(leader) {
				anchor = group.Leader
			} else if leader.Disposition != ports.ProcessOther && !waitOwned {
				for _, id := range witnesses[1:] {
					obs, err := p.Inspect(ctx, id)
					if err == nil && matches(obs) {
						anchor = id
						break
					}
				}
			}
			members, err := p.Members(ctx, group.PGID)
			if err != nil {
				return nil, false, err
			}
			if len(members) == 0 && leader.Disposition != ports.ProcessLive {
				// Darwin can omit a terminating process from the group listing before
				// its exact PID reports an exit. Check the last known identities
				// before treating an empty listing as proof of cleanup.
				for _, id := range witnesses {
					obs, err := p.Inspect(ctx, id)
					if err != nil {
						return nil, false, err
					}
					if obs.Disposition == ports.ProcessLive && matches(obs) {
						members = append(members, id)
					}
				}
				if len(members) == 0 {
					return nil, true, nil
				}
			}
			if anchor.PID == 0 {
				return nil, false, ErrProcessUnknown
			}
			again, err := p.Inspect(ctx, anchor)
			if err != nil || !matches(again) {
				// Another waiter can reap the last member before or after
				// enumeration. Recheck identity and membership once in either case.
				if err == nil && !waitOwned && again.Disposition == ports.ProcessAbsent && attempt == 0 &&
					(len(members) == 0 || len(members) == 1 && members[0] == anchor) {
					continue
				}
				return nil, false, errors.Join(ErrProcessUnknown, err)
			}
			witnesses = append([]ports.ProcessIdentity{group.Leader}, members...)
			return members, false, nil
		}
	}
	for _, sig := range []unix.Signal{unix.SIGTERM, unix.SIGKILL} {
		members, gone, err := check()
		if gone {
			return ports.ProcessExited, nil
		}
		if err != nil {
			return ports.ProcessUnknown, err
		}
		if waitOwned {
			// The unique Wait owner is holding the unreaped PID across the signal.
			if err = unix.Kill(-group.PGID, sig); err != nil && !missing(err) {
				return ports.ProcessUnknown, errors.Join(ErrProcessUnknown, err)
			}
		} else {
			for _, id := range members {
				if err = ctx.Err(); err != nil {
					return ports.ProcessUnknown, err
				}
				if err = signalExact(id, group.PGID, sig); err != nil && !missing(err) {
					return ports.ProcessUnknown, errors.Join(ErrProcessUnknown, err)
				}
			}
		}
		until := time.Now().Add(grace)
		for time.Now().Before(until) {
			_, gone, err = check()
			if gone {
				return ports.ProcessExited, nil
			}
			if err != nil {
				return ports.ProcessUnknown, err
			}
			if err = pause(ctx, 30*time.Millisecond); err != nil {
				return ports.ProcessUnknown, err
			}
		}
	}
	_, gone, err := check()
	if gone {
		return ports.ProcessExited, nil
	}
	return ports.ProcessUnknown, errors.Join(ErrProcessUnknown, err)
}

func pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func newGroup(session bool) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: session, Setpgid: !session}
}
