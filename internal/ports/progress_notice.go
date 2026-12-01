package ports

import (
	"fmt"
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
	parts := strings.Split(key, ":")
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
