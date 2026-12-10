package daemon

import (
	"time"

	"golang.org/x/sys/unix"
)

// bootMillis is when this machine started, in milliseconds since the epoch, to within the
// clock's drift.
func bootMillis() int64 {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts) != nil {
		return 0
	}
	return time.Now().UnixMilli() - ts.Nano()/int64(time.Millisecond)
}
