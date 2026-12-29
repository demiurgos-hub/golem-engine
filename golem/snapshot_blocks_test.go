package golem

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func blockWorld(t *testing.T, n int) *Server {
	if n == 0 {
		return NewServer(ServerConfig{CellSize: 8})
	}
	cfg := threeRegions()
	cfg.Sites = nil
	for i := range n {
		cfg.Sites = append(cfg.Sites, Point{X: float64(i%4)*40 - 60, Y: float64(i/4)*20 - 30})
	}
	s, err := NewPartitionedServer(ServerConfig{CellSize: 8}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSnapshotGameRestore(t *testing.T) {
	for _, pair := range [][2]int{{0, 0}, {9, 16}, {16, 9}, {1, 0}, {0, 1}} {
		s := blockWorld(t, pair[0])
		w := s.Workers()[0]
		if err := w.CreateEntity(&meshEntity{walkingEntity: person(5, -60)}); err != nil {
			t.Fatal(err)
		}
		w.OnSnapshotCapture(func(c *SnapshotCapture) error {
			value := []byte("clock")
			err := c.PutBlock("world", value)
			clear(value)
			return err
		})
		path := filepath.Join(t.TempDir(), "world")
		if err := <-s.SaveSnapshot("x", path); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"ordinary", "strict", "content"} {
			dst := blockWorld(t, pair[1])
			if err := dst.LoadSnapshot(path, "x", restoreMeshEntity); err == nil {
				t.Fatal("missing validator")
			}
			committed := false
			dst.OnSnapshotRestore(func(blocks snapshot.Blocks) (func(), error) {
				if string(blocks["world"]) != "clock" {
					t.Fatal(blocks)
				}
				return func() { committed = true }, nil
			})
			bad := errors.New("bad record")
			if err := dst.LoadSnapshotStrict(path, "x", func(snapshot.Record) (Entity, error) { return nil, bad }); !errors.Is(err, bad) || committed {
				t.Fatal("published partial state", err)
			}
			var err error
			switch kind {
			case "ordinary":
				err = dst.LoadSnapshot(path, "x", restoreMeshEntity)
			case "strict":
				err = dst.LoadSnapshotStrict(path, "x", restoreMeshEntity)
			case "content":
				hash := strings.Repeat("a", 64)
				if err = <-s.SaveContentSnapshot("x", hash, path+".json"); err == nil {
					err = dst.LoadContentSnapshot(path+".json", "x", hash, restoreMeshEntity)
				}
			}
			if err != nil || !committed {
				t.Fatal(pair, kind, err)
			}
		}
	}
}
func TestSnapshotDuplicateBlocks(t *testing.T) {
	s := blockWorld(t, 2)
	for _, w := range s.Workers() {
		w.OnSnapshotCapture(func(c *SnapshotCapture) error { _ = c.PutBlock("clock", nil); return nil })
	}
	if _, err := s.CaptureSnapshot("x"); err == nil {
		t.Fatal("duplicate block accepted")
	}
}
