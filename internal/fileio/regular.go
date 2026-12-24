// Package fileio provides checked access to regular files on the Core host.
package fileio

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

var ErrNotRegular = errors.New("read only supports regular files")

// OpenRegular verifies the object after opening to catch replacement races.
// Callers that prohibit symlinks supply their own Lstat result.
func OpenRegular(path string, info os.FileInfo) (*os.File, error) {
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w (%s)", ErrNotRegular, info.Mode().Type())
	}
	file, err := openRead(path)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		_ = file.Close()
		return nil, fmt.Errorf("%w: read target changed or is not a regular file", fs.ErrInvalid)
	}
	return file, nil
}
