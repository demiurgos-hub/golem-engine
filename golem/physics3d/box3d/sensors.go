package box3d

import (
	"fmt"

	b "github.com/demiurgos-hub/box3d-go"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// cadence is how a world's contacts are produced: by frames or by sensor evaluation.
type cadence uint8

const (
	cadenceUnset cadence = iota
	cadenceFrames
	cadenceSensors
)

// EvaluateSensors publishes direct mutations and evaluates every sensor once at
// the current poses without stepping. It returns queued cleanup exits, then the
// sensor contacts that ended and those that began, and never reports Stay.
func (w *World) EvaluateSensors() ([]p.ContactEvent, error) {
	if err := w.guard(); err != nil {
		return nil, err
	}
	if w.cadence == cadenceFrames {
		return nil, fmt.Errorf("%w: a stepped world reports sensor contacts in its frames", p.ErrUnsupported)
	}
	if err := w.Synchronize(); err != nil {
		return nil, err
	}
	w.cadence = cadenceSensors
	native, err := w.backend.UpdateSensors()
	if err != nil {
		return nil, fmt.Errorf("physics3d: sensor evaluation: %w", err)
	}
	w.evaluations++
	events := w.cleanup
	w.cleanup = nil
	for _, ended := range native.EndEvents {
		event, ok := w.sensorContact(ended.SensorShapeId, ended.VisitorShapeId)
		if !ok || w.sensorLeafEnded(event.Pair) {
			continue
		}
		if exit, retained := w.tracker.End(event.Pair, w.evaluations, w.revision); retained {
			events = append(events, exit)
		}
	}
	for _, began := range native.BeginEvents {
		event, ok := w.sensorContact(began.SensorShapeId, began.VisitorShapeId)
		if !ok || w.sensorLeafBegan(event.Pair) {
			continue
		}
		if enter, added := w.tracker.Begin(event, w.evaluations, w.revision, w.restoring); added {
			events = append(events, enter)
		}
	}
	w.restoring = false
	return events, nil
}

// sensorContact resolves a native sensor overlap to its collider pair. A shape
// destroyed since the overlap was recorded has no binding; its pair already
// ended through the cleanup events of that mutation.
func (w *World) sensorContact(sensor, visitor b.ShapeID) (p.ContactEvent, bool) {
	sb, sok := w.lookupShapeBinding(sensor)
	vb, vok := w.lookupShapeBinding(visitor)
	if !sok || !vok || !sb.collider.desc.Roles.Sensor && !vb.collider.desc.Roles.Sensor {
		return p.ContactEvent{}, false
	}
	return motionCanonicalEvent(p.ContactEvent{Pair: p.ContactPair{A: sb.handle, B: vb.handle, Kind: p.SensorContact},
		OwnerA: sb.collider.desc.Owner, OwnerB: vb.collider.desc.Owner, Fraction: 1}), true
}

// sensorLeafBegan counts one more overlapping native leaf pair of a compound
// collider pair and reports whether the collider pair already overlapped.
func (w *World) sensorLeafBegan(pair p.ContactPair) bool {
	if !w.compoundSensorPair(pair) {
		return false
	}
	if !w.tracker.Retains(pair) {
		delete(w.sensorLeaves, pair)
	}
	if w.sensorLeaves == nil {
		w.sensorLeaves = map[p.ContactPair]int{}
	}
	w.sensorLeaves[pair]++
	return w.sensorLeaves[pair] > 1
}

// sensorLeafEnded counts one fewer overlapping native leaf pair and reports
// whether other leaves of the collider pair still overlap.
func (w *World) sensorLeafEnded(pair p.ContactPair) bool {
	if !w.compoundSensorPair(pair) {
		return false
	}
	count := w.sensorLeaves[pair] - 1
	if count > 0 {
		w.sensorLeaves[pair] = count
		return true
	}
	delete(w.sensorLeaves, pair)
	return false
}

func (w *World) compoundSensorPair(pair p.ContactPair) bool {
	return len(w.colliders[pair.A].shapes) > 1 || len(w.colliders[pair.B].shapes) > 1
}

var _ p.SensorWorld = (*World)(nil)
