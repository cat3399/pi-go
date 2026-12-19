//go:build !windows

package env

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

func testMkfifo(path string, mode uint32) error {
	return syscall.Mkfifo(path, mode)
}

func testWaitPIDGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("child process %d still alive!", pid)
	}
}
