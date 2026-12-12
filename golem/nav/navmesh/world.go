package navmesh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
	navigation "github.com/demiurgos-hub/navmesh-go"
	"github.com/demiurgos-hub/navmesh-go/artifact"
	"github.com/demiurgos-hub/navmesh-go/bake"
	"github.com/demiurgos-hub/navmesh-go/dynamic"
	"github.com/demiurgos-hub/navmesh-go/geom"
)

// Stage names a slow step of Open.
type Stage string

const (
	// LoadingCache means Open looks for a cached bake of this source.
	LoadingCache Stage = "cache_loading"
	// Baking means Open bakes the whole region.
	Baking Stage = "baking"
)

// Options configures how a navigation world opens and rebuilds.
type Options struct {
	// CacheDir is where bakes are kept between runs; empty bakes every time.
	CacheDir string
	// CacheKey names what bakes the mesh, for example the pinned navmesh-go
	// revision. A cached bake is adopted on trust in its resolved geometry,
	// which can differ between library revisions, so the key must change
	// whenever the baking code does. Open adds the Go toolchain, the
	// architecture and the source and settings fingerprints itself. CacheDir
	// needs a key of letters, digits, '.', '-' and '_'.
	CacheKey string
	// BakeWorkers is how many goroutines Open bakes on; zero uses every
	// processor. Open returns before any tick, so the bake may take them all.
	BakeWorkers int
	// LiveWorkers is how many goroutines a later rebuild bakes on, beside the
	// world's one background goroutine; zero and one bake on that goroutine.
	// A rebuild competes with a running tick for processors.
	LiveWorkers int
	// Progress is called on Open's goroutine before each slow step.
	Progress func(Stage)
	// Failed receives a change the world refused and a rebuild that failed. It
	// runs on the background goroutine and must not call the world. A failed
	// rebuild leaves its tiles dirty for the next change.
	Failed func(error)
}

// Opened describes how a world got its first mesh.
type Opened struct {
	// Cached is whether a cached bake was adopted instead of baking.
	Cached bool
	// CachePath is the cache file read or written; empty without CacheDir.
	CachePath string
	// CacheError is why an existing cache file was not used.
	CacheError error
	// BakeTime is how long the bake took; zero when Cached.
	BakeTime time.Duration
	// Artifact measures the encoded bake; zero without CacheDir.
	Artifact ArtifactStats
}

// ArtifactStats measures a bake against the limits of the portable artifact
// decoder: a bake over a limit could be written but never read back.
type ArtifactStats struct {
	Tiles int
	// MaxTilePolygons is the largest polygon count of one tile, and MaxTile
	// that tile as "x/z/layer".
	MaxTilePolygons int32
	MaxTile         string
	// Elements counts collection entries and array elements together, as the
	// decoder budgets them.
	Elements, ElementLimit uint64
	Bytes, ByteLimit       uint64
}

// World is one changing navigation mesh: one profile over one region, usually
// one per space. Open bakes it or adopts a cached bake. Afterwards the tick
// stages placed and removed objects with Place and Remove and calls Update once,
// which publishes a finished rebuild and hands the tick's changes to the
// world's background goroutine. Readers on the tick use Query.
//
// Every method except Backend's result is for the tick goroutine alone.
type World struct {
	world   *dynamic.World
	backend *Backend
	profile surface.ProfileID
	opened  Opened
	updates *updates
	// view and query are the tick's query over the committed snapshot.
	view  *view
	query *worldQuery
}

// worldQuery is the tick's query. Unlike a query of the backend, it repairs a
// route found on an earlier publication of its world: the tick ends its lease
// on a replaced mesh at once, and a follower keeps its route across that.
type worldQuery struct{ *query }

// RepairPath trims a route to the current location and regenerates its
// corners. The route may come from an earlier publication of this world, whose
// view is released: tiles that did not change are carried over to the committed
// mesh, a changed remainder becomes a partial route, and Stale asks for a new
// search.
func (q *worldQuery) RepairPath(ctx context.Context, previous surface.Route, current surface.Location, f surface.Filter) surface.PathResult {
	path, ok := previous.(*route)
	if !ok || path == nil || path.view.owner != q.view.owner {
		return surface.PathResult{Status: stale()}
	}
	position, ok := q.surface(current)
	if !ok {
		return surface.PathResult{Status: stale()}
	}
	var filter navigation.Filter
	if err := convertFilter(f, &filter); err != nil {
		return surface.PathResult{Status: invalid(err)}
	}
	r := q.query.query.RepairPath(ctx, path.value, position, filter)
	out := surface.PathResult{Status: status(r.Status)}
	if r.Path != nil {
		out.Route = &route{r.Path, q.view}
	}
	return out
}

// Open bakes source for config on every processor, or adopts the cached bake of
// exactly this source and configuration, and starts the world's background
// goroutine. Close stops it.
func Open(ctx context.Context, source *Source, config WorldConfig, options Options) (*World, error) {
	if ctx == nil {
		return nil, errors.New("nav/navmesh: nil context")
	}
	if source == nil {
		return nil, errors.New("nav/navmesh: nil source")
	}
	if options.BakeWorkers < 0 || options.LiveWorkers < 0 {
		return nil, errors.New("nav/navmesh: negative worker count")
	}
	baked, err := config.bake()
	if err != nil {
		return nil, err
	}
	baked.Workers = options.BakeWorkers
	if baked.Workers == 0 {
		baked.Workers = runtime.GOMAXPROCS(0)
	}
	w := &World{profile: config.Profile.ID}
	if w.world, err = bakedWorld(ctx, source.scene, baked, options, &w.opened); err != nil {
		return nil, err
	}
	if err = w.world.SetWorkers(options.LiveWorkers); err != nil {
		return nil, err
	}
	if w.backend, err = NewDynamic(w.world); err != nil {
		return nil, err
	}
	w.updates = newUpdates(w.world, options.Failed)
	return w, nil
}

func bakedWorld(ctx context.Context, scene geom.Scene, config bake.Config, options Options, opened *Opened) (*dynamic.World, error) {
	progress := options.Progress
	if progress == nil {
		progress = func(Stage) {}
	}
	if options.CacheDir == "" {
		progress(Baking)
		start := time.Now()
		world, err := dynamic.New(ctx, scene, config)
		opened.BakeTime = time.Since(start)
		return world, err
	}
	path, err := cachePath(options.CacheDir, options.CacheKey, scene, config)
	if err != nil {
		return nil, err
	}
	opened.CachePath = path
	progress(LoadingCache)
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		bundle, err := artifact.Decode(data, artifact.DefaultLimits())
		if err == nil {
			var world *dynamic.World
			if world, err = dynamic.Adopt(ctx, scene, config, bundle); err == nil {
				opened.Cached, opened.Artifact = true, artifactStats(bundle, len(data))
				return world, nil
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		opened.CacheError = err
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	progress(Baking)
	start := time.Now()
	world, err := dynamic.New(ctx, scene, config)
	if err != nil {
		return nil, err
	}
	bundle, err := world.Snapshot().Bundle()
	if err != nil {
		return nil, err
	}
	encoded, err := artifact.Encode(bundle)
	if err != nil {
		return nil, err
	}
	opened.Artifact, opened.BakeTime = artifactStats(bundle, len(encoded)), time.Since(start)
	if err = writeFileAtomically(path, encoded); err != nil {
		return nil, fmt.Errorf("nav/navmesh: publish navigation cache: %w", err)
	}
	return world, nil
}

// cachePath names a bake by the caller's key, the Go toolchain and the
// architecture, which together fix source resolution, and by the public source
// and settings fingerprints, which isolate it from unrelated game content.
func cachePath(dir, key string, scene geom.Scene, config bake.Config) (string, error) {
	if !validCacheKey(key) {
		return "", errors.New("nav/navmesh: the navigation cache needs a key of letters, digits, '.', '-' and '_'")
	}
	source, err := scene.Fingerprint()
	if err != nil {
		return "", err
	}
	settings, err := config.Fingerprint()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "navigation", key, cacheToolchain(), source+"-"+settings+".nav"), nil
}

func validCacheKey(key string) bool {
	if key == "" || strings.Trim(key, ".") == "" {
		return false
	}
	for _, r := range key {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// cacheToolchain names the compiler and architecture as one path element.
func cacheToolchain() string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return '_'
	}, runtime.Version()+"-"+runtime.GOARCH)
}

func writeFileAtomically(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".cache-*")
	if err != nil {
		return err
	}
	name := temporary.Name()
	defer os.Remove(name)
	_, writeError := temporary.Write(data)
	closeError := temporary.Close()
	if writeError != nil {
		return writeError
	}
	if closeError != nil {
		return closeError
	}
	err = os.Rename(name, path)
	// Windows can deny a replacement while another worker reads a bake that
	// won the same cold-start race. Only accept an identical publication.
	if runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission) && cacheMatches(path, data) {
		return nil
	}
	return err
}

func cacheMatches(path string, data []byte) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
		return false
	}
	var buf [32 << 10]byte
	for len(data) > 0 {
		n := min(len(data), len(buf))
		if _, err := io.ReadFull(file, buf[:n]); err != nil || !bytes.Equal(buf[:n], data[:n]) {
			return false
		}
		data = data[n:]
	}
	return true
}

// artifactStats counts the portable construction data, not source triangles or
// native runtime allocations. Collection entries count beside array elements
// because the artifact decoder budgets both together.
func artifactStats(bundle artifact.Bundle, encodedBytes int) ArtifactStats {
	limits := artifact.DefaultLimits()
	stats := ArtifactStats{Tiles: len(bundle.Tiles), ElementLimit: limits.MaxElements, Bytes: uint64(encodedBytes), ByteLimit: limits.MaxBytes}
	stats.Elements = uint64(len(bundle.Links)) + uint64(len(bundle.Tiles))
	for _, link := range bundle.Links {
		stats.Elements += uint64(len(link.Profiles))
	}
	for _, tile := range bundle.Tiles {
		p := tile.Parameters
		if polygons := p.PolyCount + p.OffMeshConCount; polygons > stats.MaxTilePolygons {
			stats.MaxTilePolygons, stats.MaxTile = polygons, fmt.Sprintf("%d/%d/%d", tile.Key.X, tile.Key.Z, tile.Key.Layer)
		}
		if !tile.Empty {
			for _, count := range []int{len(p.Verts), len(p.Polys), len(p.PolyFlags), len(p.PolyAreas), len(p.DetailMeshes), len(p.DetailVerts), len(p.DetailTris), len(p.OffMeshConVerts), len(p.OffMeshConRad), len(p.OffMeshConFlags), len(p.OffMeshConAreas), len(p.OffMeshConDir), len(p.OffMeshConUserID)} {
				stats.Elements += uint64(count)
			}
		}
		stats.Elements += uint64(len(tile.Layers))
		for _, layer := range tile.Layers {
			stats.Elements += uint64(len(layer.Heights) + len(layer.Areas) + len(layer.Connections))
		}
	}
	return stats
}

// Opened reports how Open got the world's first mesh.
func (w *World) Opened() Opened { return w.opened }

// Place stages the navigation of a placed object. Its mesh follows once a
// background rebuild of the affected tiles is published by a later Update.
func (w *World) Place(p Placement) {
	if p != nil {
		w.stage(p.Changes())
	}
}

// Remove stages the removal of a placed object's navigation, whether the object
// was in the opening source or placed later.
func (w *World) Remove(p Placement) {
	if p != nil {
		w.stage(p.Removal())
	}
}

func (w *World) stage(changes dynamic.Changes) {
	if w.updates != nil && !emptyChanges(changes) {
		w.updates.queue(changes)
	}
}

// Update publishes a finished rebuild and hands the background every change
// staged since the last call, as one net change: an object removed and placed
// again in one tick, such as a gate changing state, never publishes its removal
// alone. Call it once per tick, after the tick's placements.
func (w *World) Update() {
	if w.updates != nil {
		w.updates.publish()
		w.updates.submit()
	}
	// A retained old snapshot keeps rebuilt tiles quarantined and can make the
	// next rebuild wait, so the tick's lease ends on the commit tick.
	if w.view != nil && w.view.snapshot != w.world.Snapshot() {
		w.releaseQuery()
	}
}

// Query returns the tick's query over the committed mesh and that mesh's
// revision. The query is rebuilt only after Update published a rebuild, since
// building one allocates its search node pool. Only one caller may use it at a
// time. Locations it returned are valid until the next publishing Update;
// afterwards a route can still be repaired onto the new mesh with RepairPath,
// but its corners must have been read before.
func (w *World) Query() (surface.RouteQuery, uint64, bool) {
	if w.view != nil && w.view.snapshot == w.world.Snapshot() {
		return w.query, w.view.snapshot.Revision(), true
	}
	acquired, err := w.backend.Acquire(context.Background(), w.profile)
	if err != nil {
		return nil, 0, false
	}
	created, err := acquired.NewQuery(surface.Limits{})
	if err != nil {
		acquired.Release()
		return nil, 0, false
	}
	w.releaseQuery()
	w.view, w.query = acquired.(*view), &worldQuery{created.(*query)}
	return w.query, w.view.snapshot.Revision(), true
}

func (w *World) releaseQuery() {
	if w.view != nil {
		w.view.Release()
	}
	w.view, w.query = nil, nil
}

// Revision is the committed mesh's revision. It changes when Update publishes.
func (w *World) Revision() uint64 { return w.world.Snapshot().Revision() }

// Pending reports whether a change is applied but not yet published. Changes
// the background has not taken yet do not count.
func (w *World) Pending() bool { return w.world.Pending() }

// Backend serves the world's committed mesh to the engine's agent service
// (Space.SetSurfaceNavigation) and to worker goroutines. It is safe for
// concurrent use and follows every publishing Update.
func (w *World) Backend() *Backend { return w.backend }

// Close stops the background goroutine and releases the tick's query. The world
// must not be used afterwards.
func (w *World) Close() {
	if w.updates != nil {
		w.updates.stop()
		w.updates = nil
	}
	w.releaseQuery()
}
