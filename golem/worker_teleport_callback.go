package golem

import (
	"errors"
	"time"
)

// TeleportOnTick requests a lead and its complete group move from this tick.
// Admission errors schedule no callback. While running, done runs once after
// success on the destination tick, or after rejection on the source tick.
// Remote arrivals from one source are processed as a batch before their
// successful callbacks. If the original lifetime ends before delivery, done
// receives a nil entity and ErrAuthority, even if the transfer committed.
// Use the supplied Worker, never mutable state from the submitting Worker.
// Shutdown discards pending work.
// On contention the destination first retries without blocking and may
// shift its next deadline by up to one eighth of a period. After two busy
// ticks it can wait for a progressing source for up to two tick periods
// (capped at 100 ms). Sustained contention can cause repeated overruns
// and reduce tick frequency. The simulation step stays fixed.
func (w *Worker) TeleportOnTick(entityID int64, target TeleportTarget, done func(*Worker, Entity, error)) error {
	if done == nil {
		return errors.New("golem: missing teleport callback")
	}
	if w.gateway.root.messagesStopped.Load() {
		return ErrServerNotRunning
	}
	if w.teleportCount >= 1024 {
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

// Called with the source slot. Deleting a member may supersede a queued
// local landing or a remote rejection without scheduling another callback.
func (h *handoff) queueTeleportResult(err error) {
	r := h.tickResult
	r.err = err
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
			err = w.adopt(h)
		}
		e := w.teleportEntity(h)
		if e == nil {
			err = ErrAuthority
		}
		w.teleportCount--
		r.done(w, e, err)
	}
}
