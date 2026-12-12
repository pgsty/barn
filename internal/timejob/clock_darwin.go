package timejob

import "golang.org/x/sys/unix"

const (
	continuousClock = unix.CLOCK_MONOTONIC_RAW
	awakeClock      = unix.CLOCK_UPTIME_RAW
)
