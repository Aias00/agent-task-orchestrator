package platform

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// CheckCheckoutUse detects positive host evidence of a current checkout user.
// The check is subject to the operating system's process visibility.
func CheckCheckoutUse(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	used, err := checkoutInUse(ctx, path)
	if used {
		return &ports.APIError{Code: ports.ErrCleanupBlocked, Message: "checkout_has_live_users"}
	}
	if err != nil || ctx.Err() != nil {
		return &ports.APIError{Code: ports.ErrCleanupBlocked, Message: "checkout_use_check_failed"}
	}
	return nil
}
