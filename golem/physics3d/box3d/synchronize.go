package box3d

import p "github.com/demiurgos-hub/golem-engine/golem/physics3d"

// bodyChange is what a body's committed state must catch up on at the next synchronization.
type bodyChange uint8

const (
	// poseChange is a new transform alone: nothing else of the state moved.
	poseChange bodyChange = iota + 1
	// stateChange is anything else.
	stateChange
)

// changedBody records a mutation of one body. Only that body is refreshed at the
// next synchronization unless the mutation could also have moved or woken others.
func (w *World) changedBody(h p.BodyHandle) {
	w.markBody(h, w.bodyForHandle(h), stateChange)
}

// changedPose records a SetPose. A body nothing else depends on then needs only
// its new transform published, which spares the full native state read.
func (w *World) changedPose(h p.BodyHandle, v *body) {
	w.markBody(h, v, poseChange)
}

func (w *World) markBody(h p.BodyHandle, v *body, change bodyChange) {
	w.mutated()
	if v == nil || !w.isolated(v) {
		w.dirtyAll = true
	}
	if v == nil {
		return
	}
	// Owned statics can lose their owner before synchronization. Retain the exact
	// dirty handle even while a full refresh would also reach it.
	if w.dirtyBodies == nil {
		w.dirtyBodies = make(map[p.BodyHandle]bodyChange)
	}
	w.dirtyBodies[h] = max(w.dirtyBodies[h], change)
}

// isolated reports whether mutating the body can change no other body's state:
// without dynamic bodies or joints nothing can be pushed or woken through it.
func (w *World) isolated(v *body) bool {
	return w.dynamicBodies == 0 && v.id.GetJointCount() == 0
}

func dynamicMode(mode p.MotionMode) bool { return mode == p.FreeDynamic || mode == p.DrivenCharacter }

func (w *World) synchronizeBody(h p.BodyHandle, v *body) {
	state := w.bodyState(h, v)
	// A topology or activation edit cannot move an entity between accepted
	// frames. Keep the last published pivot until the next solve, but expose
	// any actual pose edit to the server's pose-authority check.
	if w.workerHingePivots && (v.projectedPivot || len(v.joints) != 0) {
		if state.Pose == v.committed.Pose {
			state.Anchor = v.committed.Anchor
		} else {
			state.Anchor = state.Pose.Compose(v.desc.Anchor)
			v.projectedPivot = false
		}
	}
	v.committed = state
}

func (w *World) synchronizeBodies() {
	// A joint or dynamic-body mutation may wake other members of an island.
	// Refresh all movable/owned bodies, including sleeping bodies, at the
	// existing boundary.
	if w.dirtyAll {
		for h := range w.activeBodies {
			v := w.bodyForHandle(h)
			w.synchronizeBody(h, v)
		}
	}
	for h, change := range w.dirtyBodies {
		if _, active := w.activeBodies[h]; active && w.dirtyAll {
			continue
		}
		v := w.bodyForHandle(h)
		if v == nil {
			continue
		}
		if change == poseChange {
			pose := p.Pose{Position: pp(v.id.GetPosition()), Rotation: pq(v.id.GetRotation())}
			v.committed.Pose, v.committed.Anchor = pose, pose.Compose(v.desc.Anchor)
			v.committed.CenterOfMass = pp(v.id.GetWorldCenter())
			continue
		}
		w.synchronizeBody(h, v)
	}
	w.dirtyAll = false
	// Initial construction may mark the entire world. Do not retain that sparse
	// table and scan its old capacity for every later one-object edit.
	if len(w.dirtyBodies) > 128 {
		w.dirtyBodies = nil
	} else {
		clear(w.dirtyBodies)
	}
}
