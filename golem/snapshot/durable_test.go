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

// TestMkdirAllSyncsEachNewDirectory records the directory syncs: creating
// a/b/c under an existing directory syncs the directory holding each new
// one, parents first, and existing directories are not synced again.
func TestMkdirAllSyncsEachNewDirectory(t *testing.T) {
	root := t.TempDir()
	var synced []string
	syncDir = func(d string) error {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("synced %s before creating it: %v", d, err)
		}
		synced = append(synced, filepath.Clean(d))
		return nil
	}
	t.Cleanup(func() { syncDir = syncDirOS })
	target := filepath.Join(root, "a", "b", "c")
	if err := MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Clean(root), filepath.Join(root, "a"), filepath.Join(root, "a", "b")}
	if len(synced) != len(want) {
		t.Fatalf("synced %q, want %q", synced, want)
	}
	for i := range want {
		if synced[i] != want[i] {
			t.Fatalf("synced %q, want %q", synced, want)
		}
	}
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		t.Fatalf("target not created: %v", err)
	}
	synced = nil
	if err := MkdirAll(target, 0o755); err != nil || len(synced) != 0 {
		t.Fatalf("existing directory: err %v, synced %q", err, synced)
	}

	syncDir = func(string) error { return errors.New("disk gone") }
	if err := MkdirAll(filepath.Join(root, "d"), 0o755); err == nil || !bytes.Contains([]byte(err.Error()), []byte("disk gone")) {
		t.Fatalf("sync failure reported as %v", err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAll(filepath.Join(file, "x"), 0o755); err == nil {
		t.Fatal("created a directory under a file")
	}
}

// A failed directory sync after the rename is a NotDurableError: the file
// holds the new snapshot. A write that fails before the rename is not.
func TestWriteTellsNotDurableFromNotReplaced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "world.snap")
	syncDir = func(string) error { return errors.New("disk gone") }
	t.Cleanup(func() { syncDir = syncDirOS })
	err := <-WriteAsync(path, []byte("new"))
	var nd *NotDurableError
	if !errors.Is(err, ErrNotDurable) || !errors.As(err, &nd) || nd.Path != path || nd.Err.Error() != "disk gone" {
		t.Fatalf("sync failure after the rename = %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Fatalf("file holds %q after a not-durable write", got)
	}
	err = <-WriteAsync(filepath.Join(dir, "missing", "world.snap"), []byte("new"))
	if err == nil || errors.Is(err, ErrNotDurable) {
		t.Fatalf("failure before the rename = %v", err)
	}
}
