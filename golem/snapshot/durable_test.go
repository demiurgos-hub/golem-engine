package snapshot

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// chainOf lists the directories whose holding directory syncDirChain syncs
// for dir: dir and each ancestor below the root, child first.
func chainOf(t *testing.T, dir string) []string {
	t.Helper()
	dir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for d := dir; filepath.Dir(d) != d; d = filepath.Dir(d) {
		out = append(out, filepath.Dir(d))
	}
	return out
}

// recordSyncs replaces syncDir with one that records the directories it
// syncs and fails for those in fail, and forgets which directories are known
// durable.
func recordSyncs(t *testing.T, fail map[string]bool) *[]string {
	t.Helper()
	durableDirs.Clear()
	var synced []string
	syncDir = func(d string) error {
		d = filepath.Clean(d)
		synced = append(synced, d)
		if fail[d] {
			return errors.New("disk gone")
		}
		return nil
	}
	t.Cleanup(func() { syncDir = syncDirOS; durableDirs.Clear() })
	return &synced
}

// TestMkdirAllSyncsTheWholeChain records the directory syncs: creating
// a/b/c syncs the directory holding each of c, b, a and every ancestor up to
// the root, and a second call syncs nothing.
func TestMkdirAllSyncsTheWholeChain(t *testing.T) {
	root := t.TempDir()
	synced := recordSyncs(t, nil)
	target := filepath.Join(root, "a", "b", "c")
	if err := MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if want := chainOf(t, target); !slices.Equal(*synced, want) {
		t.Fatalf("synced %q, want %q", *synced, want)
	}
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		t.Fatalf("target not created: %v", err)
	}
	*synced = nil
	if err := MkdirAll(target, 0o755); err != nil || len(*synced) != 0 {
		t.Fatalf("existing durable directory: err %v, synced %q", err, *synced)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAll(filepath.Join(file, "x"), 0o755); err == nil {
		t.Fatal("created a directory under a file")
	}
}

// A sync that fails after the directory was made leaves the chain to sync
// again: the retry finds the directory but must not report it durable
// without syncing its entry.
func TestMkdirAllRetrySyncsAgain(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "snaps")
	synced := recordSyncs(t, map[string]bool{filepath.Clean(root): true})
	if err := MkdirAll(target, 0o755); err == nil || !strings.Contains(err.Error(), "disk gone") {
		t.Fatalf("sync failure reported as %v", err)
	}
	syncDir = func(d string) error { *synced = append(*synced, filepath.Clean(d)); return nil }
	*synced = nil
	if err := MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(*synced, filepath.Clean(root)) {
		t.Fatalf("retry synced %q, not the directory holding %s", *synced, target)
	}
}

// A directory someone else created (a game that makes it before the host
// starts) is synced on the first write into it: its entry and its
// ancestors', besides the file's. Later writes sync only the directory.
func TestFirstWriteSyncsAPreexistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "made-elsewhere")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	synced := recordSyncs(t, nil)
	path := filepath.Join(dir, "world.snap")
	if err := <-WriteAsync(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if want := append([]string{filepath.Clean(dir)}, chainOf(t, dir)...); !slices.Equal(*synced, want) {
		t.Fatalf("first write synced %q, want %q", *synced, want)
	}
	*synced = nil
	if err := <-WriteAsync(path, []byte("two")); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Clean(dir)}; !slices.Equal(*synced, want) {
		t.Fatalf("second write synced %q, want %q", *synced, want)
	}
	// A failing chain sync is a not-durable write: the file is replaced.
	durableDirs.Clear()
	syncDir = func(d string) error {
		if filepath.Clean(d) != filepath.Clean(dir) {
			return errors.New("disk gone")
		}
		return nil
	}
	if err := <-WriteAsync(path, []byte("three")); !errors.Is(err, ErrNotDurable) {
		t.Fatalf("chain sync failure = %v", err)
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

// A rename that reports an error has an unknown outcome, whether it renamed
// (a lost NFS reply) or not, and is told apart from a not-durable write and
// from a failure before the rename.
func TestWriteReportsAnUnknownRenameOutcome(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "world.snap")
	if err := <-WriteAsync(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { replace = replaceFile })

	// Renamed, then failed.
	replace = func(tmp, dst string) error {
		if err := replaceFile(tmp, dst); err != nil {
			return err
		}
		return errors.New("lost reply")
	}
	err := <-WriteAsync(path, []byte("new"))
	var uo *UnknownOutcomeError
	if !errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, ErrNotDurable) || !errors.As(err, &uo) || uo.Path != path {
		t.Fatalf("rename that renamed and failed = %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Fatalf("file holds %q", got)
	}
	replace = replaceFile

	// A real rename failure: the destination is a non-empty directory.
	blocked := filepath.Join(dir, "blocked")
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := <-WriteAsync(blocked, []byte("new")); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("failed rename = %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("directory holds %d entries, want the snapshot and the blocking directory only", len(entries))
	}

	// A failure before the rename is neither.
	err = <-WriteAsync(filepath.Join(dir, "missing", "world.snap"), []byte("new"))
	if err == nil || errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, ErrNotDurable) {
		t.Fatalf("failure before the rename = %v", err)
	}
}
