package gamehost

import (
	"golang.org/x/sys/unix"
	"os"
)

// Hold the directory lock for the life of a game, or during world changes.
// The kernel releases it even when a unit or controller crashes.
func lockWorld(dir string) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

func monotonicMicros() uint64 {
	var t unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &t) != nil {
		return 0
	}
	return uint64(t.Nano() / 1000)
}

// Linux reports usable physical RAM in units of info.Unit bytes.
func hostMemoryBytes() uint64 {
	var info unix.Sysinfo_t
	if unix.Sysinfo(&info) != nil {
		return 0
	}
	return uint64(info.Totalram) * uint64(info.Unit)
}
