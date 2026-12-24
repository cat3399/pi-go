//go:build !windows && !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package env

import (
	"fmt"
	"os/exec"
)

func startLocalProcess(*exec.Cmd) (localProcessTree, error) {
	return nil, fmt.Errorf("%w: process-tree ownership is unsupported on this platform", ErrUnsupported)
}
