//go:build linux

package dchistory

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// SystemClock is the Clock of the system. Its monotonic time is that since the
// boot, and includes the time that the system was suspended.
func SystemClock() Clock {
	return func() (wall, mono int64) {
		// This call cannot fail: the clock exists since Linux 2.6.39.
		var boot unix.Timespec
		_ = unix.ClockGettime(unix.CLOCK_BOOTTIME, &boot)
		return time.Now().UnixMilli(), boot.Nano() / int64(time.Millisecond)
	}
}

// lockFile fails when another process, or another handle of this one, has the
// file. The lock ends with the handle.
func lockFile(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}
