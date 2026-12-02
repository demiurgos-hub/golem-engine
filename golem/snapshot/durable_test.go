package snapshot

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestWriteAsyncReportsOnlyADurableRename holds the directory sync that
// follows the rename: the result must wait for it, the rename must already
// be in place when it runs, and its error must be the write's result.
func TestWriteAsyncReportsOnlyADurableRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "world.snap")
	if err := <-WriteAsync(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan string, 1), make(chan error)
	syncDir = func(d string) error {
		data, _ := os.ReadFile(path)
		if !bytes.Equal(data, []byte("new")) {
			t.Errorf("directory synced before the rename: file holds %q", data)
		}
		entered <- d
		return <-release
	}
	t.Cleanup(func() { syncDir = syncDirOS })

	errc := WriteAsync(path, []byte("new"))
	if got := <-entered; filepath.Clean(got) != filepath.Clean(dir) {
		t.Fatalf("synced %q, want %q", got, dir)
	}
	select {
	case err := <-errc:
		t.Fatalf("write reported %v before the directory sync finished", err)
	case <-time.After(50 * time.Millisecond):
	}
	release <- nil
	if err := <-errc; err != nil {
		t.Fatal(err)
	}

	errc = WriteAsync(path, []byte("new"))
	<-entered
	release <- errors.New("disk gone")
	if err := <-errc; err == nil || !bytes.Contains([]byte(err.Error()), []byte("disk gone")) {
		t.Fatalf("directory sync failure reported as %v", err)
	}
}

// TestDurableReplaceOnThisPlatform runs the platform's real replace and
// directory sync: replacing an existing file works and leaves no temp file.
func TestDurableReplaceOnThisPlatform(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "world.snap")
	for _, content := range []string{"first", "second"} {
		if err := <-WriteAsync(path, []byte(content)); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != content {
			t.Fatalf("file holds %q, want %q", got, content)
		}
	}
	if err := syncDirOS(dir); err != nil {
		t.Fatalf("syncDirOS: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("directory holds %d entries, want only the snapshot", len(entries))
	}
}
