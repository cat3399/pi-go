//go:build !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package env

import (
	"errors"
	"os"
	"os/exec"

	pty "github.com/aymanbagabas/go-pty"
)

func configureExecProcessGroup(_ *exec.Cmd) {}

func prepareLocalPTY(term pty.Pty) (pty.Pty, error) { return term, nil }

func closePTYSlaveAfterStart(_ pty.Pty) {}

func terminateLocalPTY(_ pty.Pty, proc *os.Process) {
	if proc != nil {
		_ = proc.Kill()
	}
}

func resolveLocalPTYShell(custom string, _ []string) (string, []string, error) {
	if custom != "" {
		return custom, nil, nil
	}
	if p, err := exec.LookPath("sh"); err == nil {
		return p, nil, nil
	}
	return "", nil, errors.New("no interactive shell found")
}
