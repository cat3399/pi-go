//go:build windows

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

func resolveLocalPTYShell(custom string, env []string) (string, []string, error) {
	if custom != "" {
		return custom, nil, nil
	}
	if p, err := exec.LookPath("pwsh.exe"); err == nil {
		return p, nil, nil
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		return p, nil, nil
	}
	if p, err := exec.LookPath("cmd.exe"); err == nil {
		return p, nil, nil
	}
	return "", nil, errors.New("no interactive shell found on Windows")
}
