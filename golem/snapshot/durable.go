package snapshot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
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
// makes the entries of dir and of every ancestor durable by syncing the
// directory holding each one, up to the root, so the directories survive a
// power loss: a write into dir that reports success is then durable even
// when dir did not exist before. It syncs them again on every call until one
// call has synced the whole chain, so a retry after a failed sync, or a
// directory someone else created, is synced too. On Windows, where
// directories cannot be synced, it relies on the file system's journal like
// the rename of a write does.
func MkdirAll(dir string, perm os.FileMode) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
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
		err := os.Mkdir(d, perm)
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		// A directory made now was not durable before, whatever an earlier
		// directory at the same path was.
		durableDirs.Delete(d)
	}
	return syncDirChain(dir)
}

// durableDirs holds the absolute paths of directories whose entry, and the
// entries of all their ancestors, were synced by this process.
var durableDirs sync.Map

// syncDirChain makes the entries of dir and of its ancestors durable: it
// syncs the directory holding each one, up to the root or the first
// directory already known durable. Directories are recorded as durable only
// once the whole chain synced, so a failure leaves the next call to sync it
// all again.
func syncDirChain(dir string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	var synced []string
	for d := dir; ; {
		if _, ok := durableDirs.Load(d); ok {
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			break // a root is held by no directory
		}
		if err := syncDir(parent); err != nil {
			return fmt.Errorf("snapshot: syncing the directory holding %s: %w", d, err)
		}
		synced = append(synced, d)
		d = parent
	}
	for _, d := range synced {
		durableDirs.Store(d, struct{}{})
	}
	return nil
}
