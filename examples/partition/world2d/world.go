// Package world2d runs connected Chipmunk regions.
package world2d

import (
	"github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/demiurgos-hub/golem-engine/golem/collision/cp"
)

// Configure installs the same game on each Worker. Actors spawn either side
// of x=0 and move under their owning session's Walk commands.
func Configure(s *golem.Server, report func(error)) {
	for _, w := range s.Workers() {
		rt := generated.NewWorkerRuntime(w)
		backend := cp.New()
		w.SetCollisionBackend(backend)
		if w.ID() == 1 {
			backend.Add(-1, collision.AABB{W: 2, H: 4}, 1, 1, false)
			backend.Update(-1, 12, 1)
		}
		w.OnConnect(func(sess *golem.Session) {
			x := float32(w.Region().Site.X)
			if w.ID() < 2 {
				x = float32(-2 + 4*w.ID())
			}
			e := generated.NewSyncedWalker(x, 0, 0, uint32(sess.ID), sess.ID)
			if err := w.SpawnAvatar(sess, e, golem.AvatarOptions{FOIRadius: 10, FOIMargin: 1}); err != nil {
				report(err)
				return
			}
			backend.AddDynamic(e.EntityID(), collision.Circle{R: .3}, 1, 1, false, 1, 1, float64(x), 0)
		})
		w.OnDisconnect(func(sess *golem.Session) { backend.Remove(sess.ID) })
		rt.Commands.OnWalk(func(_ int64, e *generated.SyncedWalker, cmd *generated.WalkCommand) {
			if cmd.Direction >= -1 && cmd.Direction <= 1 {
				backend.SetVelocity(e.EntityID(), float64(cmd.Direction)*4, 0)
				e.SetSteps(e.Steps() + 1)
			}
		})
		onError := func(_ *golem.Session, err error) { report(err) }
		rt.Commands.BindStreamHandler(onError)
		rt.Commands.BindReliableUnorderedHandler(onError)
	}
}
