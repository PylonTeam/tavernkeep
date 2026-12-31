//go:build !linux

package gamehost

import (
	"os"
	"path/filepath"
)

// Non-Linux builds run isolated fixtures only. Linux uses flock on the directory.
func lockWorld(dir string) (func(), error) {
	file := filepath.Join(dir, ".pylon-test-lock")
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	return func() { f.Close(); os.Remove(file) }, nil
}

func monotonicMicros() uint64 { return 0 }

func hostMemoryBytes() uint64 { return 0 }

func hostSpecs(Server, string, unitLimits) []SpecGroup { return nil }
