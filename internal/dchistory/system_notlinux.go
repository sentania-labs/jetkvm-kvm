//go:build !linux

package dchistory

import (
	"os"
	"time"
)

// SystemClock is the Clock of the system.
func SystemClock() Clock {
	start := time.Now()
	return func() (wall, mono int64) {
		now := time.Now()
		return now.UnixMilli(), now.Sub(start).Milliseconds()
	}
}

func lockFile(*os.File) error { return nil }
