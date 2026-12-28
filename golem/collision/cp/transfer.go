package collisioncp

import (
	"github.com/demiurgos-hub/golem-engine/golem/collision"
	cp "github.com/jakecoffman/cp/v2"
)

// CaptureBody is the legacy single-body installer. Jointed or nonportable
// bodies require ProjectBody for replicas and PrepareTransfer for migration.
func (b *CpBackend) CaptureBody(id int64) (func(collision.Backend), bool) {
	im, err := b.captureAssembly([]collision.TransferMember{{ID: id}})
	if err != nil || len(im.bodies) != 1 || len(im.joints) != 0 || transferReady(b.space) != nil ||
		checkTransferHandlers(b.space, nil, map[*cp.Body]bool{im.handles[0]: true}) != nil {
		return nil, false
	}
	body := im.bodies[0]
	return func(dst collision.Backend) {
		d, ok := dst.(*CpBackend)
		if !ok || d == nil || transferReady(d.space) != nil {
			return
		}
		if component, err := d.WorkerComponent(id); err != nil || component.Jointed || component.Anchored {
			return
		}
		next := body.stage()
		if checkTransferHandlers(d.space, []stagedBody{next}, map[*cp.Body]bool{d.entries[id].body: true}) != nil {
			return
		}
		d.Remove(id)
		d.materializeSpace()
		d.installBody(next, false)
		restoreSleep(d.space, []stagedBody{next})
	}, true
}

// LandingTest captures an independent physical volume for a single-body
// placement check. Group operations must use PrepareTransfer.
func (b *CpBackend) LandingTest(id int64) func(collision.Backend, float64, float64, float64) bool {
	e, ok := b.entries[id]
	if !ok {
		return nil
	}
	var r bodyRecord
	if e.circle != nil {
		r = deferredRecord(id, e)
	} else {
		var err error
		r, _, err = b.record(e.body, true)
		if err != nil {
			return func(collision.Backend, float64, float64, float64) bool { return false }
		}
	}
	if len(r.shapes) == 1 && r.shapes[0].sensor {
		return nil
	}
	return func(dst collision.Backend, x, y, tolerance float64) bool {
		d, ok := dst.(*CpBackend)
		if !ok || d == nil || !finite(x, y, tolerance) || tolerance < 0 || transferReady(d.space) != nil {
			return false
		}
		probe := r
		probe.position = cp.Vector{X: x, Y: y}
		exclude := map[*cp.Body]bool{d.entries[id].body: true}
		return d.validatePlacement([]stagedBody{probe.stage()}, exclude, map[int64]collision.TransferMember{id: {ID: id}}, tolerance, nil) == nil
	}
}

// TeleportBody moves an independent body without resetting its velocity.
// Rejected moves do nothing. Use TryTeleportBody to inspect the error.
func (b *CpBackend) TeleportBody(id int64, x, y float64) {
	_ = b.TryTeleportBody(id, x, y)
}
