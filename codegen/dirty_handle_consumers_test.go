package codegen

import (
	"bytes"
	"strings"
	"testing"
)

const goScalarFlushContract = `package generated

import (
	"bytes"
	"context"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/interest"
	"github.com/demiurgos-hub/golem-engine/golem/pb"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

func TestRetainDirectUpdatesWithInterestClient(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s := golem.NewServer(golem.ServerConfig{TickRate: 60, CellSize: 8, StateUpdateLane: golem.StateUpdateLaneStream})
	e := &SyncedCounter{entityID: 257}
	s.OnConnect(func(session *golem.Session) {
		if _, exists := s.Get(e.EntityID()); !exists {
			if err := s.CreateEntity(e, session.ID); err != nil {
				t.Error(err)
				return
			}
		}
		s.AssignFOI(session.ID, e.EntityID(), 10, 1)
	})
	batches := make(chan [][]byte, 3)
	s.OnUpdates(func(batch [][]byte) {
		select {
		case batches <- batch:
		case <-ctx.Done():
		}
	})
	httpServer := httptest.NewServer(s.WebSocketHandler())
	defer httpServer.Close()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != context.Canceled {
			t.Errorf("server stopped: %v", err)
		}
	}()
	dial := func() *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, "ws"+httpServer.URL[4:], nil)
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	owner := dial()
	defer owner.CloseNow()
	var other *websocket.Conn
	var retained [][][]byte
	var expected [][]byte
	for step := range 3 {
		if step > 0 {
			if err := s.Post(func(*golem.Server) {
				e.SetScore(int32(step))
				e.SetBalance(int64(-step))
			}); err != nil {
				t.Fatal(err)
			}
		}
		_, ownerFrame, err := owner.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if step == 0 {
			// Admit the second client only once the owner has its spawn.
			other = dial()
			defer other.CloseNow()
		}
		_, frame, err := other.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var batch [][]byte
		select {
		case batch = <-batches:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		var auth, public []byte
		if step == 0 {
			auth, err = e.FullUpdate()
			if err == nil {
				public, err = e.PublicFullUpdate()
			}
		} else {
			auth, err = e.MarshalDeltaMask(counterFieldScore | counterFieldBalance)
			if err == nil {
				public, err = e.MarshalDeltaMask(counterFieldScore)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		if step > 0 && bytes.Equal(auth, public) {
			t.Fatalf("step %d: no owner-only change", step)
		}
		if !bytes.Equal(ownerFrame, golem.WrapEntityUpdate(auth)) {
			t.Fatalf("step %d: owner received %x, expected authoritative update %x", step, ownerFrame, auth)
		}
		if !bytes.Equal(frame, golem.WrapEntityUpdate(public)) {
			t.Fatalf("step %d: non-owner received %x, expected public update %x", step, frame, public)
		}
		retained = append(retained, batch)
		expected = append(expected, auth)
	}
	for i, b := range retained {
		if len(b) != 1 || cap(b) != 1 || cap(b[0]) != len(b[0]) || !bytes.Equal(b[0], expected[i]) {
			t.Fatalf("step %d: retained %x, want authoritative update %x", i, b, expected[i])
		}
	}
}

func TestCompactScalarSlots(t *testing.T) {
	r := registry.NewRegistry()
	e := &SyncedCounter{entityID: 257}
	if err := r.AddOwned(e, 9); err != nil { t.Fatal(err) }
	r.SetInterestSlot(257, 0)
	if _, err := r.FlushAll(); err != nil { t.Fatal(err) }
	var result registry.FlushResult
	var slots [1]registry.CompactSlot
	var slab []byte
	for i := 0; i < 3; i++ {
		e.SetScore(int32(i-1))
		e.SetPosition(-3, float32(i))
		if i == 2 { e.SetBalance(-99) }
		clear(slots[:])
		buf, meta, n, err := r.FlushAllWithCompactSlots(&result, slab[:0], 1, nil, slots[:])
		if err != nil || n != 1 || len(meta) != 1 { t.Fatalf("flush %v: %v", n, err) }
		slab = buf
		mask := e.LastFlushMask()
		d := e.deltaFromMaskLocked(mask)
		if result.DeltaIDs[0] != 257 || result.Deltas[0] != nil { t.Fatalf("unexpected datagram delta %+v",result) }
		w := &pb.Writer{}
		w.Int64(d.EntityId).Uint64(d.Revision).Uint64(mask)
		d.EntityId,d.Revision = 0,0
		want := w.Raw(d.Marshal()).Finish()
		got := e.Golem_AppendCompactDeltaMask([]byte{77},mask)
		if got[0] != 77 || !bytes.Equal(got[1:],want) { t.Fatalf("compact %x want %x",got,want) }
		c := slots[0]
		if i == 2 {
			if c.Mask != 0 || len(slab) != 0 { t.Fatal("shared private fields") }
		} else if c.ID!=257 || !c.Scoped || c.Owner!=9 || c.Mask!=mask || !bytes.Equal(slab[c.Off:c.Off+c.Len],want) { t.Fatalf("wrong compact slot %+v",c) }
		_, _, n, err = r.FlushAllWithCompactSlots(&result, slab[:0], 1, nil, slots[:])
		if err != nil || n != 0 || e.LastFlushMask() != 0 { t.Fatal("clean compact poll retained dirty state") }
	}
}

func TestDirectWrappedScalarFlush(t *testing.T) {
	r := registry.NewRegistry()
	m := interest.NewManager(8)
	var result registry.FlushResult
	var slab []byte
	var hot [1]registry.SlotDeltaHot
	var owner [1]registry.SlotDeltaOwner
	const id = 257
	for generation := range 2 {
		if generation != 0 {
			r.DeleteEntity(id)
		}
		e := &SyncedCounter{entityID: id}
		if err := r.Add(e); err != nil {
			t.Fatal(err)
		}
		m.UpdateGrid(r)
		if slot, ok := m.LookupSlot(id); !ok || slot != 0 || !r.AllDirectReporters() {
			t.Fatalf("direct slot not bound: %d, %v", slot, ok)
		}
		// Encode the generated Delta message independently of the direct
		// scalar writer, including explicit zeroes and signed varints.
		ordinary := func(mask uint64) []byte {
			d := e.deltaFromMaskLocked(mask)
			return pb.AppendFramedMessage(nil, _golemEntityTagCounterDelta, d.golemAppendMarshal(nil))
		}
		flush := func(mask, public uint64) {
			t.Helper()
			clear(hot[:])
			buf, meta, n, err := r.FlushAllWrappedInto(&result, slab[:0], 1, true, hot[:], owner[:], nil)
			slab = buf
			if err != nil || len(meta) != 0 || e.LastFlushMask() != mask {
				t.Fatalf("mask %x: err %v, fallback %v, last %x", mask, err, meta, e.LastFlushMask())
			}
			if mask == 0 {
				if n != 0 || len(result.Deltas) != 0 || len(slab) != 0 || hot[0].AuthLenFlags != 0 {
					t.Fatal("unexpected clean delta")
				}
				return
			}
			raw := ordinary(mask)
			if n != 1 || !slices.Equal(result.DeltaIDs, []int64{id}) || len(result.Deltas) != 1 || !bytes.Equal(result.Deltas[0], raw) {
				t.Fatalf("mask %x: raw deltas %x, want %x", mask, result.Deltas, raw)
			}
			auth := golem.WrapEntityUpdate(raw)
			h := hot[0]
			flags := registry.PackSlotDeltaFlags(uint32(len(auth)), public != mask, public != 0)
			if h.AuthLenFlags != flags || !bytes.Equal(slab[h.AuthOff:h.AuthOff+uint32(len(auth))], auth) {
				t.Fatalf("mask %x: descriptor %+v, slab %x, want flags %x auth %x", mask, h, slab, flags, auth)
			}
			if public != mask {
				var want []byte
				if public != 0 {
					want = golem.WrapEntityUpdate(ordinary(public))
				}
				o := owner[0]
				if o.ID != id || !bytes.Equal(slab[o.PubOff:o.PubOff+o.PubLen], want) {
					t.Fatalf("mask %x: public descriptor %+v, want %x", mask, o, want)
				}
			}
		}
		flush(0, 0)
		if !slices.Equal(result.SpawnIDs, []int64{id}) {
			t.Fatalf("generation %d: spawn IDs %v", generation, result.SpawnIDs)
		}
		e.SetScore(-7)
		flush(counterFieldScore, counterFieldScore)
		e.SetBalance(-99)
		flush(counterFieldBalance, 0)
		e.SetScore(0)
		e.SetBalance(0)
		flush(counterFieldScore|counterFieldBalance, counterFieldScore)
		flush(0, 0)
		e.SetPosition(-3, 5)
		flush(counterFieldPosX|counterFieldPosY, counterFieldPosX|counterFieldPosY)
	}
}
`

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

	"github.com/demiurgos-hub/golem-engine/golem/interest"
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

func TestFullUpdateReusesDestination(t *testing.T) {
	a:=&SyncedActor{entityID: 11}
	buf:=make([]byte,0,128)
	if got:=testing.AllocsPerRun(1000,func(){
		buf=a.Golem_AppendFullUpdate(buf[:0],false)
	});got!=0{
		t.Fatalf("simple full update allocated %v times",got)
	}
}

func TestDirectReplicationFrames(t *testing.T) {
	a := &SyncedActor{entityID: 11}
	a.SetBlob(bytes.Repeat([]byte{92}, 512))
	buf := []byte{7}
	want, err := a.FullUpdate()
	if err != nil {
		t.Fatal(err)
	}
	if got := a.Golem_AppendFullUpdate(buf, false); got[0] != 7 || !bytes.Equal(got[1:], want) {
		t.Fatal("full update changed")
	}
}

func TestInterestObservesMovementAfterFlush(t *testing.T) {
	r := registry.NewRegistry()
	a, b := &SyncedActor{entityID: 1}, &SyncedActor{entityID: 2}
	b.SetPosition(20, 1)
	for _, e := range []*SyncedActor{a, b} {
		if err := r.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	managers := []*interest.Manager{interest.NewManager(16), interest.NewManager(16)}
	var ar interest.DiffArena
	for _, m := range managers {
		m.AssignFOI(1, 1, 5, 1)
		m.UpdateGrid(r)
		m.ComputeDiffsInto(&ar, nil)
	}
	dirtyHandleFlush(t, r)
	dirtyHandleFlush(t, r)
	b.SetPosition(2, 1)
	dirtyHandleFlush(t, r)
	dirtyHandleFlush(t, r)
	for i, m := range managers {
		m.UpdateGrid(r)
		m.ComputeDiffsInto(&ar, nil)
		if len(ar.Entered) != 1 || ar.Entered[0] != 2 {
			t.Fatalf("manager %d missed movement after flush: %v", i, ar.Entered)
		}
	}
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
