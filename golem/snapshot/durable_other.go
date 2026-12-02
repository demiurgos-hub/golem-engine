//go:build !windows

package snapshot

import (
	"errors"
	"os"
	"syscall"
)

// replaceFile renames tmp over path: rename(2) replaces an existing file
// atomically.
func replaceFile(tmp, path string) error { return os.Rename(tmp, path) }

// syncDirOS syncs directory dir, so a rename into it survives a power loss.
// File systems that cannot sync a directory (EINVAL, ENOTSUP) are accepted
// without the guarantee.
func syncDirOS(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		err = nil
	}
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
