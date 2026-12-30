package golem

import (
	"errors"
	"fmt"
	"reflect"
)

// ErrWorkerCommandType reports an incompatible destination or payload.
var ErrWorkerCommandType = errors.New("golem: incompatible Worker command type")

// WorkerCommandTarget is an internal command destination selected by generated
// Go bindings. Use WorkerEntityTarget or WorkerTarget to construct one.
type WorkerCommandTarget struct {
	entity int64
	worker WorkerID
	fixed  bool
}

// WorkerEntityTarget follows the entity lifetime captured at admission.
func WorkerEntityTarget(id int64) WorkerCommandTarget {
	return WorkerCommandTarget{entity: id}
}

// WorkerTarget addresses a specific Worker, including ID zero on ordinary servers.
func WorkerTarget(id WorkerID) WorkerCommandTarget {
	return WorkerCommandTarget{worker: id, fixed: true}
}

type workerCommandHandler struct {
	entity bool
	match  func(Entity) bool
	call   func(WorkerID, Entity, any) (any, error)
}

// RegisterEntityWorkerCommand installs or replaces this Worker's handler for
// the generated payload type C. E may be Entity or a specific entity type.
// A nil handler unregisters C. Handlers run exclusively on the receiving tick.
func RegisterEntityWorkerCommand[C any, E Entity](w *Worker, handler func(WorkerID, E, C) (any, error)) {
	key := reflect.TypeFor[C]()
	m := w.messaging()
	if handler == nil {
		m.handlers.Delete(key)
		return
	}
	h := &workerCommandHandler{
		entity: true,
		call: func(from WorkerID, target Entity, command any) (any, error) {
			return handler(from, target.(E), command.(C))
		},
	}
	if reflect.TypeFor[E]() != reflect.TypeFor[Entity]() {
		h.match = func(e Entity) bool {
			_, ok := e.(E)
			return ok
		}
	}
	m.handlers.Store(key, h)
}

// RegisterWorkerCommand installs or replaces this Worker's tick handler for a
// Worker-targeted generated payload type C. A nil handler unregisters C.
func RegisterWorkerCommand[C any](w *Worker, handler func(WorkerID, C) (any, error)) {
	key := reflect.TypeFor[C]()
	m := w.messaging()
	if handler == nil {
		m.handlers.Delete(key)
		return
	}
	m.handlers.Store(key, &workerCommandHandler{
		call: func(from WorkerID, _ Entity, command any) (any, error) {
			return handler(from, command.(C))
		},
	})
}

// SendWorkerCommand queues an owned command value for deferred one-way
// delivery. Generated Go bindings copy mutable data before calling this
// function. The concrete Go payload type identifies the command. A nil error
// means admission, even for local sends. Handler return values are discarded.
func SendWorkerCommand(from *Worker, target WorkerCommandTarget, command any) error {
	return sendWorkerCommand(from, target, command, nil)
}

func sendWorkerCommand(from *Worker, target WorkerCommandTarget, command any, completion workerMessageCompletion) error {
	if from == nil || from.Server == nil || from.worker != from {
		return ErrWorkerUnavailable
	}
	if command == nil {
		return from.rejectMessage(ErrWorkerCommandType)
	}
	msg := &workerMessage{from: from.id, command: command, completion: completion}
	if target.fixed {
		if target.worker < 0 || int(target.worker) >= len(from.gateway.workers) {
			return from.rejectMessage(fmt.Errorf("%w: %d", ErrWorkerUnavailable, target.worker))
		}
		return from.enqueueMessageForWorker(msg, from.gateway.workers[target.worker])
	}
	msg.key = workerMessageKey{target.entity, from.messageAuthority(target.entity).lifetime}
	return from.enqueueMessageForWorker(msg, nil)
}

// Resolve again on the receiving tick. No handler or mutable game state
// from a previous authority travels with the message.
func (w *Worker) commandHandler(msg *workerMessage, target Entity) (*workerCommandHandler, error) {
	value, ok := w.messaging().handlers.Load(reflect.TypeOf(msg.command))
	if !ok {
		return nil, fmt.Errorf("%w for %T on Worker %d", ErrWorkerCommandHandler, msg.command, w.id)
	}
	h := value.(*workerCommandHandler)
	if h.entity != (msg.key.lifetime != 0) {
		return nil, fmt.Errorf("%w: wrong destination for %T", ErrWorkerCommandType, msg.command)
	}
	if h.match != nil {
		if target == nil {
			// Admission only inspects the dynamic type. During withdrawal
			// neither registry may have the entity. The receiving tick always
			// checks the final authoritative instance before dispatch.
			target, _ = w.Get(msg.key.id)
		}
		if target != nil && !h.match(target) {
			return nil, fmt.Errorf("%w: %T cannot target %T (entity %d)", ErrWorkerCommandType, msg.command, target, msg.key.id)
		}
	}
	return h, nil
}
