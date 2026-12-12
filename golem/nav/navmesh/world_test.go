package navmesh

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
	"github.com/demiurgos-hub/navmesh-go/dynamic"
	"github.com/demiurgos-hub/navmesh-go/geom"
)

func TestConcurrentCachePublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "world.nav")
	data := make([]byte, 65537)
	data[len(data)-1] = 1
	if cacheMatches(path, data) {
		t.Fatal("missing cache accepted")
	}
	if err := writeFileAtomically(path, data); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := writeFileAtomically(path, data); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if !cacheMatches(path, data) || cacheMatches(path, data[:len(data)-1]) || cacheMatches(path, make([]byte, len(data))) {
		t.Fatal("expected only an exact cache match")
	}
}

// floorAssets holds one 4 m by 8 m floor.
type floorAssets struct{}

func (floorAssets) NavigationAssets() []geom.Asset {
	return []geom.Asset{{ID: "floor", Vertices: []geom.Vec3{{X: -2, Z: -4}, {X: -2, Z: 4}, {X: 2, Z: 4}, {X: 2, Z: -4}}, Triangles: []geom.Triangle{{Indices: [3]uint32{0, 1, 2}, Area: 1}, {Indices: [3]uint32{0, 2, 3}, Area: 1}}}}
}

// placedFloors is a placement of floor instances, as an Object Template's placed navigation is.
type placedFloors []geom.Instance

func (p placedFloors) Changes() dynamic.Changes { return dynamic.Changes{Instances: p} }
func (p placedFloors) Removal() dynamic.Changes {
	var ch dynamic.Changes
	for _, v := range p {
		ch.RemoveInstances = append(ch.RemoveInstances, v.ID)
	}
	return ch
}

// floorAt places the floor asset centred on x, leaving its revision to the world.
func floorAt(id string, x float64) placedFloors {
	return placedFloors{{ID: id, AssetID: "floor", Transform: geom.Translation(geom.Vec3{X: x})}}
}

const hostedFloor = "Terrains/0/root/floor"

// worldSource hosts one floor at x=-2 in an 8 m map, leaving x>0 unwalkable.
func worldSource() (*Source, WorldConfig) {
	source := NewSource(floorAssets{})
	source.Add(floorAt(hostedFloor, -2))
	config := DefaultWorldConfig("world-test", surface.Vec3{X: -4, Y: -1, Z: -4}, surface.Vec3{X: 4, Y: 3, Z: 4})
	config.TileSize = 16
	return source, config
}

func openWorld(t *testing.T, options Options) *World {
	t.Helper()
	source, config := worldSource()
	w, err := Open(context.Background(), source, config, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	return w
}

func worldLocation(t *testing.T, w *World, x float64) (surface.Location, bool) {
	t.Helper()
	query, _, ok := w.Query()
	if !ok {
		t.Fatal("no navigation")
	}
	r := query.Project(context.Background(), surface.Vec3{X: x, Y: .1}, surface.ProjectionOptions{Horizontal: .3, Up: .5, Down: .5}, surface.Filter{})
	return r.Location, r.Code == surface.Complete
}

func walkable(t *testing.T, w *World, x float64) bool {
	t.Helper()
	_, ok := worldLocation(t, w, x)
	return ok
}

// tickUntil calls Update as a game's tick does until done or the deadline.
func tickUntil(t *testing.T, w *World, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("navigation update was not published: %+v", w.world.Status())
		}
		w.Update()
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWorldPublishesPlacedAndRemovedObjectsOnUpdate(t *testing.T) {
	w := openWorld(t, Options{})
	if !walkable(t, w, -2) || walkable(t, w, 2) {
		t.Fatal("hosted floor navigation is wrong")
	}
	if opened := w.Opened(); opened.Cached || opened.CachePath != "" || w.Revision() != 1 {
		t.Fatalf("a world without a cache directory opened as %+v at revision %d", opened, w.Revision())
	}
	live := floorAt("live/1/root/floor", 2)
	w.Place(live)
	if walkable(t, w, 2) {
		t.Fatal("navigation changed before the tick published it")
	}
	tickUntil(t, w, func() bool { return walkable(t, w, 2) })
	if w.Revision() != 2 || w.Pending() {
		t.Fatalf("the placement published as revision %d, pending %v", w.Revision(), w.Pending())
	}
	from, _ := worldLocation(t, w, -2)
	to, _ := worldLocation(t, w, 2)
	query, _, _ := w.Query()
	if path := query.FindPath(context.Background(), from, to, surface.Filter{}); path.Code != surface.Complete {
		t.Fatalf("the placed floor did not join the hosted navigation: %+v", path.Status)
	}
	if query.PathPossible(from, to).Code != surface.Complete {
		t.Fatal("the joined floors are in different regions")
	}

	w.Remove(floorAt(hostedFloor, -2))
	tickUntil(t, w, func() bool { return !walkable(t, w, -2) })
	if !walkable(t, w, 2) {
		t.Fatal("removing one object removed another's navigation")
	}

	// The backend serves the same committed mesh to an agent service.
	view, err := w.Backend().Acquire(context.Background(), "human")
	if err != nil {
		t.Fatal(err)
	}
	defer view.Release()
	if view.Revision() != w.Revision() || w.Backend().CurrentRevision("human") != w.Revision() {
		t.Fatalf("the backend serves revision %d, the world %d", view.Revision(), w.Revision())
	}
}

// TestWorldSwapsAnObjectUnderOnePlacement follows a gate changing state: the placement keeps its element ID while one
// state's navigation replaces the other's.
func TestWorldSwapsAnObjectUnderOnePlacement(t *testing.T) {
	w := openWorld(t, Options{})
	open := floorAt("Buildings/live/1/root/floor", 2)
	w.Place(open)
	tickUntil(t, w, func() bool { return walkable(t, w, 2) })
	// The closed state has no navigation of its own.
	w.Remove(open)
	w.Place(placedFloors{})
	tickUntil(t, w, func() bool { return !walkable(t, w, 2) })
	w.Remove(placedFloors{})
	w.Place(open)
	tickUntil(t, w, func() bool { return walkable(t, w, 2) })
	if !walkable(t, w, -2) {
		t.Fatal("swapping one placement changed another's navigation")
	}
}

func TestWorldCacheAdoptsUnchangedSourcesAndRebakesChanges(t *testing.T) {
	root, key := t.TempDir(), strings.Repeat("a", 40)
	start := func(source *Source, config WorldConfig, key string) Opened {
		t.Helper()
		var stages []Stage
		w, err := Open(context.Background(), source, config, Options{CacheDir: root, CacheKey: key, Progress: func(stage Stage) { stages = append(stages, stage) }})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if !walkable(t, w, -2) {
			t.Fatal("navigation opened without the hosted floor")
		}
		opened := w.Opened()
		if baked := slices.Contains(stages, Baking); baked == opened.Cached || stages[0] != LoadingCache {
			t.Fatalf("stages %v do not match %+v", stages, opened)
		}
		// A bake this small can measure zero on a coarse clock, so only an adopted cache has a fixed bake time.
		if opened.Cached && opened.BakeTime != 0 || opened.Artifact.Tiles == 0 || opened.Artifact.Bytes == 0 || opened.Artifact.Elements == 0 ||
			opened.Artifact.ElementLimit == 0 || opened.Artifact.ByteLimit == 0 || opened.Artifact.MaxTile == "" {
			t.Fatalf("incomplete report %+v", opened)
		}
		return opened
	}
	source, config := worldSource()
	first := start(source, config, key)
	if first.Cached {
		t.Fatal("first start did not bake")
	}
	if again := start(source, config, key); !again.Cached || again.CachePath != first.CachePath || again.Artifact != first.Artifact {
		t.Fatalf("unchanged source was rebaked or measured differently: %+v, first %+v", again, first)
	}
	for _, change := range []string{"key", "placement", "settings"} {
		t.Run(change, func(t *testing.T) {
			source, config := worldSource()
			key := key
			switch change {
			case "key":
				key = strings.Repeat("d", 40)
			case "placement":
				source.scene.Instances[0].Transform = geom.Translation(geom.Vec3{X: -2, Y: .1})
			case "settings":
				config.Profile.Radius += .1
			}
			if opened := start(source, config, key); opened.Cached || opened.CachePath == first.CachePath {
				t.Fatal("changed navigation reused a stale bake")
			}
		})
	}

	if toolchain := filepath.Base(filepath.Dir(first.CachePath)); toolchain != cacheToolchain() || !strings.Contains(toolchain, runtime.GOARCH) {
		t.Fatalf("cache path %s is not keyed by the resolving toolchain", first.CachePath)
	}
	if rel, err := filepath.Rel(root, first.CachePath); err != nil || filepath.ToSlash(filepath.Dir(filepath.Dir(rel))) != "navigation/"+key {
		t.Fatalf("cache path %s is not under navigation/<key>", first.CachePath)
	}
	if err := os.WriteFile(first.CachePath, []byte("not a bundle"), 0600); err != nil {
		t.Fatal(err)
	}
	if replaced := start(source, config, key); replaced.Cached || replaced.CacheError == nil {
		t.Fatalf("an unreadable cache was not replaced: %+v", replaced)
	}
	if !start(source, config, key).Cached {
		t.Fatal("the replaced cache was not reused")
	}

	for _, invalid := range []string{"", ".", "..", "a/b", `a\b`, "a b"} {
		if _, err := Open(context.Background(), source, config, Options{CacheDir: root, CacheKey: invalid}); err == nil {
			t.Fatalf("cache key %q accepted", invalid)
		}
	}
}

// TestWorldSourceRevisionsLeaveTheCacheNameUnchanged covers a game moving from explicit first revisions to revision
// zero: both name the same cached bake, so the move costs no rebake.
func TestWorldSourceRevisionsLeaveTheCacheNameUnchanged(t *testing.T) {
	root, key := t.TempDir(), "builder-1"
	_, config := worldSource()
	var opened []Opened
	for _, revision := range []uint64{1, 0} {
		source := NewSource(floorAssets{})
		floor := floorAt(hostedFloor, -2)
		floor[0].Revision = revision
		source.Add(floor)
		if floor[0].Revision != revision {
			t.Fatal("adding a placement changed the caller's copy")
		}
		w, err := Open(context.Background(), source, config, Options{CacheDir: root, CacheKey: key})
		if err != nil {
			t.Fatal(err)
		}
		opened = append(opened, w.Opened())
		w.Close()
	}
	if opened[0].Cached || !opened[1].Cached || opened[0].CachePath != opened[1].CachePath {
		t.Fatalf("revision zero named another bake: %+v", opened)
	}
}

func TestWorldWorkerCountsLeaveTheCacheUnchanged(t *testing.T) {
	source, config := worldSource()
	var first []byte
	for _, workers := range []int{1, 3, 8} {
		root := t.TempDir()
		var path string
		for _, start := range []string{"baked", "adopted"} {
			w, err := Open(context.Background(), source, config, Options{CacheDir: root, CacheKey: "builder-1", BakeWorkers: workers, LiveWorkers: 2})
			if err != nil {
				t.Fatal(err)
			}
			if _, desired, _ := w.world.Desired(); desired.Workers != 2 {
				t.Fatalf("a %s world rebuilds on %d workers", start, desired.Workers)
			}
			if w.Opened().Cached != (start == "adopted") {
				t.Fatalf("the second start was not %s", start)
			}
			path = w.Opened().CachePath
			w.Close()
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = data
		} else if !slices.Equal(first, data) {
			t.Fatalf("the bake on %d workers wrote a different cache", workers)
		}
	}
	if _, err := Open(context.Background(), source, config, Options{LiveWorkers: -1}); err == nil {
		t.Fatal("a negative worker count was accepted")
	}
}

// TestQueuedChangesApplyAsOneNetChange follows a gate swap queued while the background is busy: its removal and
// re-addition reach the mesh as one replacement, so the ground is never published without either state.
func TestQueuedChangesApplyAsOneNetChange(t *testing.T) {
	instance := func(id string, x float64) geom.Instance {
		return geom.Instance{ID: id, AssetID: "floor", Transform: geom.Translation(geom.Vec3{X: x})}
	}
	var pending pendingChanges
	pending.add(dynamic.Changes{RemoveInstances: []string{"gate/frame", "gate/open", "kept"}})
	pending.add(dynamic.Changes{Instances: []geom.Instance{instance("gate/frame", 2), instance("gate/closed", 2)}})
	pending.add(dynamic.Changes{Instances: []geom.Instance{instance("blueprint", 2)}})
	pending.add(dynamic.Changes{RemoveInstances: []string{"blueprint"}})
	pending.add(dynamic.Changes{Instances: []geom.Instance{instance("kept", 2)}})
	pending.add(dynamic.Changes{RemoveInstances: []string{"kept"}})
	changes, ok := pending.take()
	if !ok {
		t.Fatal("the net change was empty")
	}
	var upserts []string
	for _, v := range changes.Instances {
		upserts = append(upserts, v.ID)
	}
	if !slices.Equal(upserts, []string{"gate/frame", "gate/closed"}) || !slices.Equal(changes.RemoveInstances, []string{"gate/open", "kept"}) {
		t.Fatalf("net change: upserts %v, removals %v", upserts, changes.RemoveInstances)
	}
	if _, ok := pending.take(); ok {
		t.Fatal("taking the net change did not clear it")
	}

	pending.add(dynamic.Changes{Instances: []geom.Instance{instance("placed", 2)}})
	pending.add(dynamic.Changes{RemoveInstances: []string{"placed"}})
	if changes, ok := pending.take(); ok {
		t.Fatalf("an element placed and removed again changed the mesh: %+v", changes)
	}

	// A gate swapped on one tick and destroyed on the next, before the background took either: its kept element was
	// in the source all along, so it is removed.
	var swapped, destroyed pendingChanges
	swapped.add(dynamic.Changes{RemoveInstances: []string{"gate/frame"}})
	swapped.add(dynamic.Changes{Instances: []geom.Instance{instance("gate/frame", 2)}})
	destroyed.add(dynamic.Changes{RemoveInstances: []string{"gate/frame"}})
	pending.merge(&swapped)
	pending.merge(&destroyed)
	if changes, _ := pending.take(); len(changes.Instances) != 0 || !slices.Equal(changes.RemoveInstances, []string{"gate/frame"}) {
		t.Fatalf("a destroyed gate kept its element: %+v", changes)
	}

	// The folded swap is a change the dynamic world accepts as it is: the element keeps its ID while its geometry
	// moves, and revision zero lets it replace the hosted floor's element in one revision.
	w := openWorld(t, Options{})
	pending.add(dynamic.Changes{RemoveInstances: []string{hostedFloor}})
	pending.add(dynamic.Changes{Instances: []geom.Instance{instance(hostedFloor, 2)}})
	changes, _ = pending.take()
	before := w.world.Status().Revision
	if _, err := w.world.Apply(changes); err != nil {
		t.Fatal(err)
	}
	if after := w.world.Status().Revision; after != before+1 {
		t.Fatalf("the swap took %d revisions", after-before)
	}
	// An explicit revision that does not advance is refused for a changed element, which is why placements carry zero.
	stale := instance(hostedFloor, -2)
	stale.Revision = 1
	if _, err := w.world.Apply(dynamic.Changes{Instances: []geom.Instance{stale}}); err == nil {
		t.Fatal("a changed element kept an explicit revision")
	}
}

// TestOneTicksChangesReachTheBackgroundTogether follows a gate changing state: the background never sees its removal
// before the tick submits the placement that replaces it.
func TestOneTicksChangesReachTheBackgroundTogether(t *testing.T) {
	w := openWorld(t, Options{})
	queued := func() bool {
		w.updates.mu.Lock()
		defer w.updates.mu.Unlock()
		return !w.updates.queued.empty()
	}
	w.Remove(floorAt(hostedFloor, -2))
	if queued() {
		t.Fatal("the removal reached the background before the tick submitted it")
	}
	w.Place(floorAt(hostedFloor, 2))
	w.Update()
	if !w.updates.staged.empty() {
		t.Fatal("the tick kept changes it should have submitted")
	}
	tickUntil(t, w, func() bool { return walkable(t, w, 2) && !walkable(t, w, -2) })
	if w.Revision() != 2 {
		t.Fatalf("one tick's swap published %d revisions", w.Revision()-1)
	}
}

func TestWorldQueryIsReusedUntilAnUpdatePublishes(t *testing.T) {
	w := openWorld(t, Options{})
	first, revision, ok := w.Query()
	if !ok || revision != w.Revision() {
		t.Fatal("no navigation")
	}
	if again, _, _ := w.Query(); again != first {
		t.Fatal("a second lookup on the same snapshot built a new query")
	}
	if leases := w.world.RetentionStats().Leases; leases != 1 {
		t.Fatalf("the tick holds %d leases", leases)
	}
	stale, _ := worldLocation(t, w, -2)
	w.Place(floorAt("live/1/root/floor", 2))
	// The publishing tick itself must end the lease on the replaced snapshot.
	tickUntil(t, w, func() bool { return w.view == nil })
	if stats := w.world.RetentionStats(); stats.Leases != 0 || stats.RetiredGenerations != 0 {
		t.Fatalf("the replaced snapshot is still retained: %+v", stats)
	}
	if !walkable(t, w, 2) {
		t.Fatal("the lease ended without a publication")
	}
	rebuilt, revision, ok := w.Query()
	if !ok || rebuilt == first || revision != 2 {
		t.Fatal("the lookup after a publication reused the old snapshot's query")
	}
	if w.view.snapshot != w.world.Snapshot() {
		t.Fatal("the rebuilt query does not read the committed snapshot")
	}
	fresh, _ := worldLocation(t, w, -2)
	if rebuilt.PathPossible(stale, fresh).Code != surface.Stale {
		t.Fatal("a location of the replaced snapshot was accepted")
	}
}

// TestWorldQueryRepairsARouteOfAnEarlierPublication follows a path follower across a publication: its route survives
// where the mesh did not change, although the tick no longer holds the mesh the route was found on.
func TestWorldQueryRepairsARouteOfAnEarlierPublication(t *testing.T) {
	// A 32 m map keeps the placed floor's tiles apart from the route's.
	wide := func() *World {
		source := NewSource(floorAssets{})
		source.Add(floorAt(hostedFloor, -2))
		config := DefaultWorldConfig("world-test", surface.Vec3{X: -4, Y: -1, Z: -4}, surface.Vec3{X: 28, Y: 3, Z: 4})
		config.TileSize = 16
		w, err := Open(context.Background(), source, config, Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Close)
		return w
	}
	w := wide()
	query, _, _ := w.Query()
	from, _ := worldLocation(t, w, -3)
	to, _ := worldLocation(t, w, -1)
	found := query.FindPath(context.Background(), from, to, surface.Filter{})
	if found.Code != surface.Complete || len(found.Route.Corners()) == 0 {
		t.Fatalf("no route on the hosted floor: %+v", found.Status)
	}
	// A floor placed at the far end of the map leaves the route's tiles as they were.
	w.Place(floorAt("live/1/root/floor", 24))
	tickUntil(t, w, func() bool { return walkable(t, w, 24) })
	query, _, _ = w.Query()
	here, ok := worldLocation(t, w, -2.5)
	if !ok {
		t.Fatal("the hosted floor left the mesh")
	}
	repaired := query.RepairPath(context.Background(), found.Route, here, surface.Filter{})
	if repaired.Code != surface.Complete || repaired.Route == nil {
		t.Fatalf("a route over unchanged tiles was not carried over: %+v", repaired.Status)
	}
	corners := repaired.Route.Corners()
	if end := corners[len(corners)-1].Position; end.X < -1.2 || end.X > -.8 {
		t.Fatalf("the repaired route ends at %+v", end)
	}
	// The backend's own queries keep refusing routes of a released view.
	view, err := w.Backend().Acquire(context.Background(), "human")
	if err != nil {
		t.Fatal(err)
	}
	defer view.Release()
	plain, err := view.NewQuery(surface.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	at := plain.Project(context.Background(), surface.Vec3{X: -2.5, Y: .1}, surface.ProjectionOptions{Horizontal: .3, Up: .5, Down: .5}, surface.Filter{})
	if r := plain.(surface.CorridorQuery).RepairPath(context.Background(), found.Route, at.Location, surface.Filter{}); r.Code != surface.Stale {
		t.Fatalf("a backend query repaired a released view's route: %+v", r.Status)
	}
	// A route of another world is foreign.
	other := wide()
	otherQuery, _, _ := other.Query()
	there, _ := worldLocation(t, other, -2.5)
	if r := otherQuery.RepairPath(context.Background(), found.Route, there, surface.Filter{}); r.Code != surface.Stale {
		t.Fatalf("a world repaired another world's route: %+v", r.Status)
	}
}

func TestWorldReportsRefusedChangesAndStopsOnClose(t *testing.T) {
	var mu sync.Mutex
	var failures []error
	w := openWorld(t, Options{Failed: func(err error) {
		mu.Lock()
		defer mu.Unlock()
		failures = append(failures, err)
	}})
	w.Place(placedFloors{{ID: "live/1/root/floor", AssetID: "missing", Transform: geom.Identity()}})
	tickUntil(t, w, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(failures) != 0
	})
	if !strings.Contains(failures[0].Error(), "navigation change rejected") || w.Pending() {
		t.Fatalf("refused change: %v, pending %v", failures[0], w.Pending())
	}
	// The world keeps working after a refused change.
	w.Place(floorAt("live/2/root/floor", 2))
	tickUntil(t, w, func() bool { return walkable(t, w, 2) })

	done := w.updates.done
	w.Close()
	select {
	case <-done:
	default:
		t.Fatal("closing left the background goroutine running")
	}
	if w.view != nil || w.world.RetentionStats().Leases != 0 {
		t.Fatal("closing kept the tick's lease")
	}
	w.Close()
	w.Update()
	w.Place(floorAt("live/3/root/floor", 2))
}
