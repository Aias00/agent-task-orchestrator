package ports

type NotificationMode string

const (
	NotificationQuiet   NotificationMode = "quiet"
	NotificationNormal  NotificationMode = "normal"
	NotificationVerbose NotificationMode = "verbose"

	NotificationModeSuppressed ErrorCode = "NOTIFICATION_MODE_SUPPRESSED"
)

func (p NotificationPolicy) ProgressEnabled() bool {
	return p.Enabled && p.Mode != NotificationQuiet && p.ProgressInterval > 0
}
