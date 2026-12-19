//go:build !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package env

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	pty "github.com/aymanbagabas/go-pty"
)

func configureExecProcessGroup(_ *exec.Cmd) {}

func killProcessTree(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	if err := proc.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

func openRegularLocalReadFile(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegularFile, path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		_ = file.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegularFile, path)
	}
	return file, opened, nil
}

func prepareLocalPTY(term pty.Pty) (pty.Pty, error) { return term, nil }

func closePTYSlaveAfterStart(_ pty.Pty) {}

func terminateLocalPTY(_ pty.Pty, proc *os.Process) {
	if proc != nil {
		_ = proc.Kill()
	}
}

func resolveLocalShell(custom string, _ []string) (string, []string, error) {
	if custom != "" {
		return custom, []string{"-c"}, nil
	}
	if p, err := exec.LookPath("sh"); err == nil {
		return p, []string{"-c"}, nil
	}
	return "", nil, errors.New("no shell found")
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
