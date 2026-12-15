package codegen

import (
	"bytes"
	"strings"
	"testing"
)

// goDirtyHandleContract registers generated server entities in a registry and
// checks that the registry flushes them only after a change, with the same
// output as polling: the changes from before publication on the flush after
// the spawn, one delta per changed tick whichever setter made the change, the
// flush mask reset on the first clean tick, and nothing after ApplyState. A
// wrapper reports like the entity it embeds, and one that overrides
// FlushUpdate and declines the handle is still asked every tick.
const goDirtyHandleContract = `package generated

import (
	"bytes"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func dirtyHandleFlush(t *testing.T, r *registry.Registry) registry.FlushResult {
	t.Helper()
	res, err := r.FlushAll()
	if err != nil {
		t.Fatal(err)
	}
	return res
}

type wrappedBeacon struct {
 *SyncedBeacon
 called bool
}
func (b *wrappedBeacon) FlushUpdate() ([]byte,error) {
 b.called = true
 return b.SyncedBeacon.FlushUpdate()
}

func TestStreamDeltaParity(t *testing.T) {
 r := registry.NewRegistry()
 a, ref := &SyncedBeacon{entityID: 71}, &SyncedBeacon{entityID: 71}
 wrapper := &wrappedBeacon{SyncedBeacon: &SyncedBeacon{entityID: 72}}
 if err := r.Add(a); err != nil {t.Fatal(err)}
 if err := r.Add(wrapper); err != nil {t.Fatal(err)}
 if _,ok:=r.AppendInterestPositions(nil);ok { t.Fatal("wrapper must use Position") }
 dirtyHandleFlush(t,r)
 var buf registry.FlushBuffer
 if _, err := r.FlushAllInto(&buf); err != nil || !wrapper.called {t.Fatal("skipped custom flush", err)}
 for _, x := range []float32{100,0,-0.75} {
  a.SetPosition(x, -x)
  ref.SetPosition(x, -x)
  got, err := r.FlushAllInto(&buf)
  if err != nil {t.Fatal(err)}
  want, err := ref.FlushUpdate()
  if err != nil || len(got.Deltas)!=1 || len(buf.Public)!=1 || !buf.Public[0] || !bytes.Equal(got.Deltas[0],want) || a.LastFlushMask()!=ref.LastFlushMask() {
   t.Fatalf("stream %x, normal %x, public %v, error %v",got.Deltas,want,buf.Public,err)
  }
  if clean, err := r.FlushAllInto(&buf); err!=nil || len(clean.Deltas)!=0 || a.LastFlushMask()!=0 { t.Fatal("uncleared delta",err) }
 }
}

func TestInterestPositions(t *testing.T) {
 r := registry.NewRegistry()
 a := &SyncedActor{entityID: 7}
 a.SetPosition(10,-5)
 if err:=r.Add(a);err!=nil {t.Fatal(err)}
 check:=func(){
  t.Helper()
  points,ok:=r.AppendInterestPositions(nil)
  x,y:=a.Position()
  if !ok||len(points)!=1||points[0]!=(registry.InterestPoint{ID:7,X:x,Y:y}){t.Fatalf("position %v want %v %v",points,x,y)}
 }
 check()
 state:=a.FullState()
 a.SetPosition(-7,100)
 check()
 a.ApplyState(state)
 check()
}

func TestDirtyHandleFlushesOnlyChangedEntities(t *testing.T) {
	r := registry.NewRegistry()
	a := &SyncedActor{entityID: 7}
	a.SetBlob([]byte{1}) // changed before it is published
	idle := &SyncedActor{entityID: 8}
	for _, e := range []*SyncedActor{a, idle} {
		if err := r.Add(e); err != nil {
			t.Fatal(err)
		}
		if e.golem_dirtyHandle == nil {
			t.Fatal("a generated entity registered itself must report its changes")
		}
	}
	if res := dirtyHandleFlush(t, r); len(res.Spawns) != 2 || len(res.Deltas) != 0 {
		t.Fatalf("spawn flush: %d spawns, %d deltas", len(res.Spawns), len(res.Deltas))
	}
	if res := dirtyHandleFlush(t, r); len(res.DeltaIDs) != 1 || res.DeltaIDs[0] != 7 {
		t.Fatalf("flush after the spawn: deltas for %v, want the change made before publication", res.DeltaIDs)
	}
	if res := dirtyHandleFlush(t, r); len(res.Deltas) != 0 || a.LastFlushMask() != 0 {
		t.Fatalf("clean flush: %d deltas, last flush mask %d", len(res.Deltas), a.LastFlushMask())
	}
	for name, change := range map[string]func(){
		"SetPosition": func() { a.SetPosition(3, 4) },
		"SetBlob":     func() { a.SetBlob([]byte{2, 3}) },
		"SetChunks":   func() { a.SetChunks([][]byte{{1}}) },
		"SetLabels":   func() { a.SetLabels([]string{"x"}) },
	} {
		change()
		res := dirtyHandleFlush(t, r)
		if len(res.DeltaIDs) != 1 || res.DeltaIDs[0] != 7 || a.LastFlushMask() == 0 {
			t.Fatalf("%s: deltas for %v, last flush mask %d", name, res.DeltaIDs, a.LastFlushMask())
		}
		if res := dirtyHandleFlush(t, r); len(res.Deltas) != 0 || a.LastFlushMask() != 0 {
			t.Fatalf("%s: flush after the delta: %d deltas, last flush mask %d", name, len(res.Deltas), a.LastFlushMask())
		}
	}

	// ApplyState clears the changes, so nothing is sent for them.
	st := a.FullState()
	a.SetBlob([]byte{9})
	a.ApplyState(st)
	if res := dirtyHandleFlush(t, r); len(res.Deltas) != 0 {
		t.Fatalf("flush after ApplyState: %d deltas", len(res.Deltas))
	}
	// A revision bump has no field to send.
	a.BumpStateRevision()
	if res := dirtyHandleFlush(t, r); len(res.Deltas) != 0 {
		t.Fatalf("flush after BumpStateRevision: %d deltas", len(res.Deltas))
	}

	// Deleted and registered again, it reports to its new handle.
	old := a.golem_dirtyHandle
	r.DeleteEntity(7)
	a.SetBlob([]byte{4})
	if err := r.Add(a); err != nil {
		t.Fatal(err)
	}
	if a.golem_dirtyHandle == nil || a.golem_dirtyHandle == old {
		t.Fatal("registering again must bind a new handle")
	}
	dirtyHandleFlush(t, r)
	if res := dirtyHandleFlush(t, r); len(res.DeltaIDs) != 1 {
		t.Fatalf("flush after registering again: deltas for %v", res.DeltaIDs)
	}
}

// dirtyHandleWrapper adds state and a hook without touching FlushUpdate, as
// game wrappers do.
type dirtyHandleWrapper struct {
	*SyncedActor
	spawned bool
}

func (w *dirtyHandleWrapper) OnSpawn() { w.spawned = true }

func TestDirtyHandleReportsThroughWrappers(t *testing.T) {
	r := registry.NewRegistry()
	w := &dirtyHandleWrapper{SyncedActor: &SyncedActor{entityID: 9}}
	if err := r.Add(w); err != nil {
		t.Fatal(err)
	}
	if w.golem_dirtyHandle == nil || w.golem_dirtyHandle.Entity() != registry.Entity(w) || !w.spawned {
		t.Fatal("a wrapper must report through the entity it embeds, registered as the wrapper")
	}
	dirtyHandleFlush(t, r)
	dirtyHandleFlush(t, r)
	w.SetPosition(1, 2)
	if res := dirtyHandleFlush(t, r); len(res.DeltaIDs) != 1 || res.DeltaIDs[0] != 9 {
		t.Fatalf("flush after a wrapped setter: deltas for %v", res.DeltaIDs)
	}
	if res := dirtyHandleFlush(t, r); len(res.Deltas) != 0 || w.LastFlushMask() != 0 {
		t.Fatalf("flush after the delta: %d deltas, last flush mask %d", len(res.Deltas), w.LastFlushMask())
	}
	if (&SyncedActor{}).BindDirtyHandle(nil) {
		t.Fatal("a nil handle must be declined")
	}
}

// dirtyHandleOwnFlush sends state of its own, which no generated setter
// reports, so it declines the handle.
type dirtyHandleOwnFlush struct {
	*SyncedActor
	extra []byte
}

func (w *dirtyHandleOwnFlush) FlushUpdate() ([]byte, error)               { return w.extra, nil }
func (w *dirtyHandleOwnFlush) BindDirtyHandle(*registry.DirtyHandle) bool { return false }

func TestDirtyHandleDeclinedByWrapperIsPolled(t *testing.T) {
	r := registry.NewRegistry()
	w := &dirtyHandleOwnFlush{SyncedActor: &SyncedActor{entityID: 9}}
	if err := r.Add(w); err != nil {
		t.Fatal(err)
	}
	if w.golem_dirtyHandle != nil {
		t.Fatal("a wrapper that declines must leave the embedded entity without a handle")
	}
	dirtyHandleFlush(t, r)
	w.extra = []byte("own state")
	for i := 0; i < 3; i++ {
		if res := dirtyHandleFlush(t, r); len(res.Deltas) != 1 || string(res.Deltas[0]) != "own state" {
			t.Fatalf("flush %d: the wrapper's FlushUpdate was not called", i)
		}
	}
}
`

// TestGoServerSettersReportEveryDirtyField renders the Go server entity and
// checks that no setter writes the dirty mask without going through
// golem_markDirty, which is what tells the registry about the change.
func TestGoServerSettersReportEveryDirtyField(t *testing.T) {
	for _, dimensions := range []int{2, 3} {
		pd := resolutionFixture(dimensions)
		tmpl, err := loadEmbeddedTemplate("templates/go_server/server.go.tmpl")
		if err != nil {
			t.Fatal(err)
		}
		for _, entity := range pd.Entities {
			entity.GoPackage, entity.GolemImport = "generated", "github.com/demiurgos-hub/golem-engine/golem"
			var b bytes.Buffer
			if err := tmpl.Execute(&b, entity); err != nil {
				t.Fatal(err)
			}
			src := b.String()
			if n := strings.Count(src, "s.dirty |="); n != 1 {
				t.Errorf("%dD %s: %d writes of the dirty mask, want only golem_markDirty's", dimensions, entity.Name, n)
			}
			if strings.Count(src, "s.golem_markDirty(") < 2 {
				t.Errorf("%dD %s: setters do not call golem_markDirty", dimensions, entity.Name)
			}
		}
	}
}
