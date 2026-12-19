//go:build windows

package env

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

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
		return nil, nil, fmt.Errorf("%w: %s (%s)", ErrNotRegularFile, path, info.Mode().Type())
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

func resolveLocalShell(custom string, env []string) (string, []string, error) {
	if custom != "" {
		if info, err := os.Stat(custom); err != nil {
			return "", nil, fmt.Errorf("shell %q: %w", custom, err)
		} else if info.IsDir() {
			return "", nil, fmt.Errorf("shell %q is a directory", custom)
		}
		return custom, []string{"-c"}, nil
	}
	for _, key := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if root := envLookup(env, key, true); root != "" {
			candidate := filepath.Join(root, "Git", "bin", "bash.exe")
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate, []string{"-c"}, nil
			}
		}
	}
	if p, err := exec.LookPath("bash.exe"); err == nil {
		return p, []string{"-c"}, nil
	}
	if p, err := exec.LookPath("cmd.exe"); err == nil {
		return p, []string{"/C"}, nil
	}
	return "", nil, errors.New("no shell found on Windows")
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
