//go:build windows

package snapshot

import "golang.org/x/sys/windows"

// replaceFile renames tmp over path with MoveFileEx: MOVEFILE_REPLACE_EXISTING
// replaces an existing file in one step on the same volume (as os.Rename
// does), and MOVEFILE_WRITE_THROUGH makes the call return only once the move
// has been flushed to disk, so a completed write survives a power loss.
func replaceFile(tmp, path string) error {
	from, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// syncDirOS is not needed on Windows: MOVEFILE_WRITE_THROUGH already flushed
// the rename, and Windows has no directory sync.
func syncDirOS(string) error { return nil }
