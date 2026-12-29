package golem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func TestPartitionContentSnapshot(t *testing.T) {
	ws := testWorkers(t)
	s := ws[0].gateway.root
	for i := range 2 {
		if err := ws[0].CreateEntity(&meshEntity{walkingEntity: person(int64(i+1), -91)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := ws[0].SetAuthorityGroup(1, 2); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	ws[0].OnTickStart(func(tick uint64) {
		if tick == 1 {
			close(started)
		}
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	path := filepath.Join(t.TempDir(), "manifest")
	hash := strings.Repeat("a", 64)
	if err := <-s.SaveContentSnapshot("fp", hash, path); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	dst := testWorkers(t)
	target := dst[0].gateway.root
	if err := target.LoadContentSnapshot(path, "fp", strings.Repeat("b", 64), restoreMeshEntity); err == nil {
		t.Fatal("wrong content pin")
	}
	if err := target.LoadContentSnapshot(path, "fp", hash, restoreMeshEntity); err != nil {
		t.Fatal(err)
	}
	if lead, ok := dst[0].AuthorityGroup(2); !ok || lead != 1 {
		t.Fatal(lead, ok)
	}
	if e, ok := dst[0].Get(1); !ok || e.(*meshEntity).spawned != 0 {
		t.Fatal("spawned")
	}
	dst[2].space0.physics = &physicsService{}
	if err := <-target.SaveContentSnapshot("fp", hash, path); err == nil {
		t.Fatal("ignored Worker physics")
	}
	if err := target.LoadContentSnapshot(path, "fp", hash, restoreMeshEntity); err == nil || !strings.Contains(err.Error(), "physics") {
		t.Fatal(err)
	}
}

func TestContentSnapshotPinsAndFreezesState(t *testing.T) {
	s := NewServer(ServerConfig{})
	e := &snapshotTestEntity{id: 5, typeName: "Monster", state: []byte{37, 2}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "save.json")
	hash := strings.Repeat("a", 64)
	done := s.SaveContentSnapshot("schema", hash, path)
	e.state[0] = 99 // Capture must already be complete; the worker owns bytes only.
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r := NewServer(ServerConfig{})
	calls := 0
	err := r.LoadContentSnapshot(path, "schema", hash, func(rec snapshot.Record) (Entity, error) {
		calls++
		if calls == 1 {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		return &snapshotTestEntity{id: rec.EntityID, typeName: rec.TypeName, state: rec.StateData}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := r.Get(5)
	if !bytes.Equal(got.(*snapshotTestEntity).state, []byte{37, 2}) {
		t.Fatal("restore applied changed/default values")
	}
}

func TestContentSnapshotRejectsMismatchBeforeCallbacks(t *testing.T) {
	for _, kind := range []string{"content", "schema", "data", "path", "definition"} {
		t.Run(kind, func(t *testing.T) {
			s := NewServer(ServerConfig{})
			if err := s.CreateEntity(&snapshotTestEntity{id: 1, typeName: "Monster", state: []byte{4}}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "save.json")
			hash := strings.Repeat("a", 64)
			if err := <-s.SaveContentSnapshot("schema", hash, path); err != nil {
				t.Fatal(err)
			}
			fingerprint := "schema"
			var manifest contentSnapshotManifest
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(data, &manifest); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "content":
				hash = strings.Repeat("b", 64)
			case "schema":
				fingerprint = "other"
			case "data":
				if err = os.WriteFile(filepath.Join(filepath.Dir(path), manifest.Snapshot), []byte("corrupt"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "path":
				manifest.Snapshot = "../outside"
				data, _ = json.Marshal(manifest)
				if err = os.WriteFile(path, data, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			r := NewServer(ServerConfig{})
			calls := 0
			err = r.LoadContentSnapshot(path, fingerprint, hash, func(rec snapshot.Record) (Entity, error) {
				calls++
				if kind != "definition" {
					t.Error("invalid manifest reached callback")
				}
				return nil, errors.New("unknown definition")
			})
			if err == nil || r.Len() != 0 {
				t.Fatal("invalid restore published", err)
			}
			if kind == "definition" && calls != 1 {
				t.Fatal("definition not validated")
			}
		})
	}
}

func TestContentSnapshotPreservesPreviousGeneration(t *testing.T) {
	s := NewServer(ServerConfig{})
	e := &snapshotTestEntity{id: 1, typeName: "Monster", state: []byte{4}}
	if err := s.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "save.json")
	hash := strings.Repeat("a", 64)
	if err := <-s.SaveContentSnapshot("schema", hash, path); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-s.SaveContentSnapshot("schema", "bad", path); err == nil {
		t.Fatal("invalid pin accepted")
	}
	current, _ := os.ReadFile(path)
	if !bytes.Equal(old, current) {
		t.Fatal("failure changed previous manifest")
	}
	e.state[0] = 8
	if err := <-s.SaveContentSnapshot("schema", hash, path); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(path), "content-*.snapshot"))
	if err != nil || len(files) != 2 {
		t.Fatal("previous generation discarded", files, err)
	}
	if err = s.SetPhysicsWorld(&physicsTestWorld{}); err != nil {
		t.Fatal(err)
	}
	if err = <-s.SaveContentSnapshot("schema", hash, path); err == nil {
		t.Fatal("physics world accepted entity-only save")
	}
}
