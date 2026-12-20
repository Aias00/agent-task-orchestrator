package ports

import (
	"encoding/hex"
	"fmt"
	"iter"
	"math"
	"strconv"
	"strings"
	"time"
)

// ProgressKey identifies only the currently due window. Missed windows are never replayed.
func ProgressKey(subject string, since, now time.Time, interval time.Duration) string {
	if subject == "" || since.IsZero() || interval < time.Minute || now.Sub(since) < interval {
		return ""
	}
	end := now.Add(interval - now.Sub(since)%interval)
	return fmt.Sprintf("progress:%s:%d:%d", subject, int64(interval/time.Minute), end.UnixMilli())
}

// ProgressSubject returns the bound run or parent only while its configured window is current.
func ProgressSubject(key string, now time.Time) (string, time.Duration) {
	window, _ := splitProgressKey(key)
	parts := strings.Split(window, ":")
	if len(parts) != 4 || parts[0] != "progress" || parts[1] == "" {
		return "", 0
	}
	minutes, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || minutes <= 0 || minutes > math.MaxInt64/int64(time.Minute) {
		return "", 0
	}
	interval := time.Duration(minutes) * time.Minute
	end, err := strconv.ParseInt(parts[3], 10, 64)
	left := time.UnixMilli(end).Sub(now)
	if err != nil || left <= 0 || left > interval {
		return "", 0
	}
	return parts[1], interval
}

// ProgressMilestone returns the checkpoint digest carried by a normal summary.
func ProgressMilestone(key string) SHA256 {
	_, milestone := splitProgressKey(key)
	return milestone
}

func splitProgressKey(key string) (string, SHA256) {
	parts := strings.SplitN(key, ":", 5)
	if len(parts) != 5 || parts[0] != "progress" || len(parts[4]) != 64 {
		return key, ""
	}
	if _, err := hex.DecodeString(parts[4]); err != nil {
		return key, ""
	}
	return key[:len(key)-65], SHA256(parts[4])
}

// NextProgressKey shares the window across modes and reports a normal
// checkpoint only when it differs from the last one that may have reached
// the destination. A muted or expired checkpoint does not become a baseline.
func NextProgressKey(window string, milestone SHA256, history iter.Seq[Notification]) string {
	if window == "" {
		return ""
	}
	parts := strings.SplitN(window, ":", 4)
	if len(parts) != 4 {
		return ""
	}
	prefix := "progress:" + parts[1] + ":"
	var last SHA256
	var lastNotice Notification
	for n := range history {
		if n.Kind != NoticeProgress || !strings.HasPrefix(n.DedupeKey, prefix) {
			continue
		}
		base, checkpoint := splitProgressKey(n.DedupeKey)
		if base == window {
			return ""
		}
		if milestone == "" || checkpoint == "" || (n.State != NoticeSent && n.State != NoticeUnknown) {
			continue
		}
		if last == "" || n.UpdatedAt.After(lastNotice.UpdatedAt) ||
			n.UpdatedAt.Equal(lastNotice.UpdatedAt) && n.DedupeKey > lastNotice.DedupeKey {
			last, lastNotice = checkpoint, n
		}
	}
	if milestone == "" {
		return window
	}
	if milestone == last {
		return ""
	}
	return window + ":" + string(milestone)
}

const OpFeishuAccess Operation = "feishu_access"

type FeishuAccess struct {
	Operator PrincipalID `json:"operator"`
	Service  PrincipalID `json:"service,omitempty"`
	Task     TaskID      `json:"task_id"`
	Node     NodeID      `json:"node,omitempty"`
	Repo     RepoAlias   `json:"repo"`
}
