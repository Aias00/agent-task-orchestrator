package platform

import (
	"context"
	"errors"
	"os/exec"
)

func checkoutInUse(ctx context.Context, path string) (bool, error) {
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-w", "-nP", "-t", "+D", path)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin", "LC_ALL=C"}
	out, err := cmd.Output()
	if len(out) > 0 {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
		return false, nil // lsof reports no matches with exit status 1.
	}
	return false, err
}
