//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package env

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	pty "github.com/aymanbagabas/go-pty"
	"golang.org/x/sys/unix"
)

func configureExecProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessTree(proc *os.Process) error {
	if proc == nil || proc.Pid <= 0 {
		return nil
	}
	groupErr := syscall.Kill(-proc.Pid, syscall.SIGKILL)
	if groupErr == nil || errors.Is(groupErr, syscall.ESRCH) {
		return nil
	}
	directErr := proc.Kill()
	if directErr == nil || errors.Is(directErr, os.ErrProcessDone) {
		return nil
	}
	return errors.Join(groupErr, directErr)
}

func openRegularLocalReadFile(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s (%s)", ErrNotRegularFile, path, info.Mode().Type())
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), path)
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

type pollableUnixPTY struct {
	pty.UnixPty
	file *os.File
}

func (p *pollableUnixPTY) Read(buf []byte) (int, error)  { return p.file.Read(buf) }
func (p *pollableUnixPTY) Write(buf []byte) (int, error) { return p.file.Write(buf) }
func (p *pollableUnixPTY) Close() error {
	return errors.Join(p.file.Close(), p.UnixPty.Close())
}

func prepareLocalPTY(term pty.Pty) (pty.Pty, error) {
	u, ok := term.(pty.UnixPty)
	if !ok {
		return term, nil
	}
	var dupFD int
	var dupErr error
	if err := u.Control(func(fd uintptr) {
		dupFD, dupErr = unix.Dup(int(fd))
	}); err != nil {
		return nil, err
	}
	if dupErr != nil {
		return nil, dupErr
	}
	unix.CloseOnExec(dupFD)
	if err := unix.SetNonblock(dupFD, true); err != nil {
		_ = unix.Close(dupFD)
		return nil, err
	}
	return &pollableUnixPTY{UnixPty: u, file: os.NewFile(uintptr(dupFD), u.Name())}, nil
}

func closePTYSlaveAfterStart(term pty.Pty) {
	if u, ok := term.(pty.UnixPty); ok && u.Slave() != nil {
		_ = u.Slave().Close()
	}
}

func terminateLocalPTY(term pty.Pty, proc *os.Process) {
	if proc == nil || proc.Pid <= 0 {
		return
	}
	if u, ok := term.(pty.UnixPty); ok {
		_ = u.Control(func(fd uintptr) {
			if fg, err := unix.IoctlGetInt(int(fd), unix.TIOCGPGRP); err == nil && fg > 0 && fg != proc.Pid {
				_ = unix.Kill(-fg, unix.SIGKILL)
			}
		})
	}
	_ = unix.Kill(-proc.Pid, unix.SIGHUP)
	time.Sleep(50 * time.Millisecond)
	_ = unix.Kill(-proc.Pid, unix.SIGKILL)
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
	if isExecutableFile("/bin/bash") {
		return "/bin/bash", []string{"-c"}, nil
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p, []string{"-c"}, nil
	}
	if isExecutableFile("/bin/sh") {
		return "/bin/sh", []string{"-c"}, nil
	}
	if p, err := exec.LookPath("sh"); err == nil {
		return p, []string{"-c"}, nil
	}
	return "", nil, errors.New("no bash or sh shell found")
}

func resolveLocalPTYShell(custom string, env []string) (string, []string, error) {
	if custom != "" {
		if info, err := os.Stat(custom); err != nil {
			return "", nil, fmt.Errorf("shell %q: %w", custom, err)
		} else if info.IsDir() {
			return "", nil, fmt.Errorf("shell %q is a directory", custom)
		}
		return custom, nil, nil
	}
	if sh := envLookup(env, "SHELL", false); sh != "" && isExecutableFile(sh) {
		return sh, nil, nil
	}
	if isExecutableFile("/bin/bash") {
		return "/bin/bash", nil, nil
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p, nil, nil
	}
	if isExecutableFile("/bin/sh") {
		return "/bin/sh", nil, nil
	}
	return "", nil, errors.New("no interactive shell found")
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode().Perm()&0o111 != 0
}
