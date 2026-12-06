package platform

import (
	"context"
	"errors"
	"os/exec"
)

func checkoutInUse(ctx context.Context, path string) (bool, error) {
	// Terse output disables warnings, so re-enable them after -t.
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-t", "+w", "+D", path)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin", "LC_ALL=C"}
	out, err := cmd.Output()
	if len(out) > 0 {
		return true, nil
	}
	if err == nil {
		return false, errors.New("lsof succeeded without reporting a PID")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
		return false, nil // lsof reports no matches with exit status 1.
	}
	return false, err
}
