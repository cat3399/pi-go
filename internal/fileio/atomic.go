package fileio

import (
	"errors"
	"os"
	"path/filepath"
)

// WritePrivate publishes owner-only settings and cache files.
func WritePrivate(target string, payload []byte) error {
	return WriteAtomic(target, payload, 0o600)
}

// WriteAtomic replaces a local file after syncing its contents. The caller
// owns parent-directory creation and serialization of read-modify-write.
func WriteAtomic(target string, payload []byte, mode os.FileMode) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() {
		if tmp != nil {
			err = errors.Join(err, tmp.Close())
		}
		if err != nil {
			if cleanup := os.Remove(name); cleanup != nil && !errors.Is(cleanup, os.ErrNotExist) {
				err = errors.Join(err, cleanup)
			}
		}
	}()
	if err := tmp.Chmod(mode.Perm()); err != nil {
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	err = tmp.Close()
	tmp = nil
	if err != nil {
		return err
	}
	return os.Rename(name, target)
}
