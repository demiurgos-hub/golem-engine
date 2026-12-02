package snapshot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrNotDurable matches (errors.Is) the error of a write that replaced the
// destination with the new snapshot but could not make the replacement
// durable: the file holds the new snapshot now, but after a power loss it
// may hold the previous one. Any other write error means the destination
// was not replaced.
var ErrNotDurable = errors.New("snapshot: replaced but not durable")

// NotDurableError is the error of a write that replaced Path but failed to
// sync its directory. It matches ErrNotDurable and unwraps to the sync error.
type NotDurableError struct {
	Path string
	Err  error
}

func (e *NotDurableError) Error() string {
	return fmt.Sprintf("snapshot: replaced %s but syncing its directory failed, so it may revert after a power loss: %v", e.Path, e.Err)
}

// Unwrap returns ErrNotDurable and the sync error.
func (e *NotDurableError) Unwrap() []error { return []error{ErrNotDurable, e.Err} }

// MkdirAll creates dir and any missing parents, as os.MkdirAll does, and
// syncs the directory holding each directory it creates, so the new
// directories survive a power loss: a write into dir that reports success
// is then durable even when dir did not exist before. Existing directories
// are left as they are. On Windows, where directories cannot be synced, it
// relies on the file system's journal like the rename of a write does.
func MkdirAll(dir string, perm os.FileMode) error {
	dir = filepath.Clean(dir)
	var missing []string
	for d := dir; ; {
		info, err := os.Stat(d)
		if err == nil {
			if !info.IsDir() {
				return &fs.PathError{Op: "mkdir", Path: d, Err: errors.New("not a directory")}
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, d)
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		d := missing[i]
		if err := os.Mkdir(d, perm); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := syncDir(filepath.Dir(d)); err != nil {
			return fmt.Errorf("snapshot: syncing the directory holding %s: %w", d, err)
		}
	}
	return nil
}
