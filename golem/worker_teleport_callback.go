package golem

import (
	"errors"
	"time"
)

// TeleportOnTick requests a lead and its complete group move from this tick.
// Successful placements reset interpolation on each rate-enabled member.
// A cross-Worker request during a group traversal returns ErrWorkerBusy.
// Admission errors schedule no callback. While running, done runs once after
// success on the destination tick, or after rejection on the source tick.
// Landing and completion share a tick. If the original lifetime ends, done
// receives a nil entity and ErrAuthority, even if the transfer committed.
// Use the supplied Worker, never mutable state from the submitting Worker.
// Shutdown discards pending work.
// A quarter-tick soft budget spreads bursts across destination ticks.
func (w *Worker) TeleportOnTick(entityID int64, target TeleportTarget, done func(*Worker, Entity, error)) error {
	if done == nil {
		return errors.New("golem: missing teleport callback")
	}
	if w.gateway.root.messagesStopped.Load() {
		return ErrServerNotRunning
	}
	if w.teleportCount >= maxTransfers {
		return ErrWorkerBusy
	}
	h := &handoff{source: w, id: entityID, target: &target, start: time.Now(), tickResult: &teleportResult{done: done}}
	if err := w.requestTeleport(h); err != nil {
		return err
	}
	w.teleportCount++
	return nil
}

type teleportResult struct {
	done     func(*Worker, Entity, error)
	lifetime uint64
	queued   bool
	err      error
}

// Called on the source tick. Deleting a member may supersede a queued
// local landing or a remote rejection without scheduling another callback.
func (h *handoff) queueTeleportResult(err error) {
	r := h.tickResult
	if r.err == nil {
		r.err = err
	}
	if !r.queued {
		r.queued = true
		h.source.teleports = append(h.source.teleports, h)
	}
}

func (w *Worker) teleportEntity(h *handoff) Entity {
	a := w.messageAuthority(h.id)
	if a.worker != w || a.lifetime != h.tickResult.lifetime {
		return nil
	}
	e, _ := w.Get(h.id)
	return e
}

func (w *Worker) drainTeleports() {
	pending := w.teleports
	w.teleports = nil
	for _, h := range pending {
		r := h.tickResult
		h.release()
		err := r.err
		if err == nil {
			err = w.teleportLocal(h)
		}
		e := w.teleportEntity(h)
		if e == nil {
			err = ErrAuthority
		}
		w.teleportCount--
		if w.fault != nil {
			return
		}
		start := time.Now()
		r.done(w, e, err)
		w.recordCallbacks(time.Since(start))
	}
}
