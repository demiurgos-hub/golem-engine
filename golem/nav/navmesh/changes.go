package navmesh

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/demiurgos-hub/navmesh-go/dynamic"
	"github.com/demiurgos-hub/navmesh-go/geom"
)

// updates applies source changes and rebuilds affected tiles off the tick: both
// cost time in proportion to the changed objects and tiles, and a large object
// or the first change on a terrain can take longer than a tick. The tick stages
// its changes and submits them whole, so the background never sees part of one
// tick, such as a gate's removal without the placement that replaces it.
// Changes submitted while it works are applied as one net change. Only the tick
// commits.
type updates struct {
	world  *dynamic.World
	failed func(error)
	wake   chan struct{}
	cancel context.CancelFunc
	done   chan struct{}

	// staged holds this tick's changes; only the tick uses it.
	staged pendingChanges

	mu     sync.Mutex
	queued pendingChanges
	ready  *dynamic.Candidate
	retry  bool
}

func newUpdates(world *dynamic.World, failed func(error)) *updates {
	ctx, cancel := context.WithCancel(context.Background())
	u := &updates{world: world, failed: failed, wake: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{})}
	go u.run(ctx)
	return u
}

// queue stages a change until the tick submits it.
func (u *updates) queue(changes dynamic.Changes) {
	u.staged.add(changes)
}

// submit hands the background every change staged since the last submission.
func (u *updates) submit() {
	if u.staged.empty() {
		return
	}
	u.mu.Lock()
	u.queued.merge(&u.staged)
	u.mu.Unlock()
	u.staged = pendingChanges{}
	u.signal()
}

func (u *updates) signal() {
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

func (u *updates) report(format string, err error) {
	if u.failed != nil {
		u.failed(fmt.Errorf(format, err))
	}
}

func (u *updates) run(ctx context.Context) {
	defer close(u.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-u.wake:
		}
		u.mu.Lock()
		changes, ok := u.queued.take()
		u.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if ok {
			if _, err := u.world.Apply(changes); err != nil {
				u.report("nav/navmesh: navigation change rejected: %w", err)
			}
		}
		if !u.world.Pending() {
			continue
		}
		candidate, err := u.world.Prepare(ctx)
		u.mu.Lock()
		failed := false
		switch {
		case err == nil:
			u.ready = candidate
		case errors.Is(err, dynamic.ErrSuperseded):
			u.signal()
		case errors.Is(err, dynamic.ErrBusy):
			u.retry = true
		case ctx.Err() != nil:
		default:
			// The failed tiles stay dirty; the next change retries them.
			failed = true
		}
		u.mu.Unlock()
		if failed {
			u.report("nav/navmesh: navigation rebuild failed: %w", err)
		}
	}
}

// publish commits a prepared rebuild on the tick and wakes the background when
// more work waits.
func (u *updates) publish() {
	u.mu.Lock()
	candidate, retry := u.ready, u.retry
	u.ready, u.retry = nil, false
	u.mu.Unlock()
	if candidate != nil {
		if err := u.world.Commit(candidate); err != nil {
			u.world.Discard(candidate)
		}
		retry = u.world.Pending()
	}
	if retry {
		u.signal()
	}
}

func (u *updates) stop() {
	u.cancel()
	<-u.done
}

// pendingChanges folds queued navigation changes into one net change. A template
// swap under one placement, such as a gate changing state, removes and then adds
// its elements; applied one at a time, the removal alone could be published and
// open the gate's ground until the addition followed. A placement's element IDs
// alternate between added and removed, so an element whose first queued change
// is a removal is in the mesh's source.
//
// Applied apart, a removed element comes back as a new one; folded, it replaces
// itself, and the dynamic world refuses a changed element that keeps an explicit
// revision. Placements therefore carry revision zero, which the dynamic world
// keeps for an unchanged element and advances for a changed one.
type pendingChanges struct {
	assets    elementChanges[geom.Asset]
	instances elementChanges[geom.Instance]
	volumes   elementChanges[geom.Volume]
	links     elementChanges[geom.Link]
}

func (c *pendingChanges) add(ch dynamic.Changes) {
	c.assets.add(ch.RemoveAssets, ch.Assets, func(v geom.Asset) string { return v.ID })
	c.instances.add(ch.RemoveInstances, ch.Instances, func(v geom.Instance) string { return v.ID })
	c.volumes.add(ch.RemoveVolumes, ch.Volumes, func(v geom.Volume) string { return v.ID })
	c.links.add(ch.RemoveLinks, ch.Links, func(v geom.Link) string { return v.ID })
}

// merge appends later changes, keeping whether each element was in the source before both.
func (c *pendingChanges) merge(later *pendingChanges) {
	c.assets.merge(&later.assets)
	c.instances.merge(&later.instances)
	c.volumes.merge(&later.volumes)
	c.links.merge(&later.links)
}

func (c *pendingChanges) empty() bool {
	return len(c.assets.order)+len(c.instances.order)+len(c.volumes.order)+len(c.links.order) == 0
}

// take returns the net change and clears it; ok is false when nothing changes.
func (c *pendingChanges) take() (ch dynamic.Changes, ok bool) {
	ch.Assets, ch.RemoveAssets = c.assets.take()
	ch.Instances, ch.RemoveInstances = c.instances.take()
	ch.Volumes, ch.RemoveVolumes = c.volumes.take()
	ch.Links, ch.RemoveLinks = c.links.take()
	return ch, !emptyChanges(ch)
}

func emptyChanges(ch dynamic.Changes) bool {
	return len(ch.Assets)+len(ch.Instances)+len(ch.Volumes)+len(ch.Links)+len(ch.RemoveAssets)+len(ch.RemoveInstances)+len(ch.RemoveVolumes)+len(ch.RemoveLinks) == 0
}

// elementChanges is the net change of one kind of navigation element, in first-queued order.
type elementChanges[T any] struct {
	order []string
	byID  map[string]*elementChange[T]
}

type elementChange[T any] struct {
	// existed is whether the element was in the source before these changes: its first change removed it.
	existed bool
	present bool
	value   T
}

// add records one change's removals before its additions, as dynamic.World.Apply orders them.
func (c *elementChanges[T]) add(removes []string, upserts []T, id func(T) string) {
	for _, key := range removes {
		c.entry(key, true).present = false
	}
	for _, v := range upserts {
		e := c.entry(id(v), false)
		e.present, e.value = true, v
	}
}

func (c *elementChanges[T]) merge(later *elementChanges[T]) {
	for _, key := range later.order {
		l := later.byID[key]
		e := c.entry(key, l.existed)
		e.present, e.value = l.present, l.value
	}
}

func (c *elementChanges[T]) entry(key string, removal bool) *elementChange[T] {
	if e, ok := c.byID[key]; ok {
		return e
	}
	if c.byID == nil {
		c.byID = map[string]*elementChange[T]{}
	}
	e := &elementChange[T]{existed: removal}
	c.byID[key] = e
	c.order = append(c.order, key)
	return e
}

// take returns the elements to add or replace and the IDs to remove; an element added and removed again is neither.
func (c *elementChanges[T]) take() (upserts []T, removes []string) {
	for _, key := range c.order {
		switch e := c.byID[key]; {
		case e.present:
			upserts = append(upserts, e.value)
		case e.existed:
			removes = append(removes, key)
		}
	}
	c.order, c.byID = nil, nil
	return upserts, removes
}
