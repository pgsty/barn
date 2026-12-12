package timejob

import "golang.org/x/sys/unix"

const (
	continuousClock = unix.CLOCK_BOOTTIME
	awakeClock      = unix.CLOCK_MONOTONIC
)
