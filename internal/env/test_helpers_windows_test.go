//go:build windows

package env

import (
	"errors"
	"testing"
)

func testMkfifo(_ string, _ uint32) error {
	return errors.New("mkfifo unsupported on windows")
}

func testWaitPIDGone(_ *testing.T, _ int) {}
