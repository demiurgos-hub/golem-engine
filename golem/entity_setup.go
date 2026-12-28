package golem

import (
	"errors"
	"fmt"
	"reflect"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// EntitySetup prepares a provisional entity before simulation or replication.
// It may return rollback even with an error. Rollback releases caller-owned
// resources only; the server releases successful physics/navigation attachments
// and schema colliders. Rollback is discarded on successful publication.
type EntitySetup func(Entity) (rollback func() error, err error)

// CreateEntityWithSetup assigns an ID, binds the server, registers schema
// colliders and calls setup while Get/Owner can resolve the provisional entity.
// All, Len, ticking, snapshots and replication exclude it until setup succeeds;
// OnSpawn runs only after publication. A nil setup simply publishes the entity.
// Failure rolls back attachments and registration without OnSpawn/OnRemove or
// lifecycle output. Cleanup errors are joined with the setup error; a setup
// panic rolls back server resources and then continues unwinding unchanged.
//
// Call before Run or on the tick goroutine, outside physics callbacks, active
// frames, restoration, the per-space simulation phase and space transfers
// (those return an error wrapping physics3d.ErrBusy). Setup must not advance simulation, change the entity
// identity, publish it itself, or mutate unrelated entities. Unattached resources
// acquired before a panic remain the callback's responsibility. Assigned IDs are
// consumed even on failure. Existing CreateEntity behavior is unchanged. The
// entity is placed in space 0; use CreateEntityWithSetupIn for another space.
func (s *Server) CreateEntityWithSetup(e Entity, setup EntitySetup, owner ...int64) error {
	return s.CreateEntityWithSetupIn(0, e, setup, owner...)
}

// CreateEntityWithSetupIn is CreateEntityWithSetup with the entity placed in
// space. EntitySpace resolves the provisional entity's space during setup.
func (s *Server) CreateEntityWithSetupIn(space SpaceID, e Entity, setup EntitySetup, owner ...int64) (err error) {
	if len(owner) > 1 {
		return fmt.Errorf("golem: CreateEntityWithSetup expects 0 or 1 owner session ID, got %d", len(owner))
	}
	if s.Partitioned() && (s.worker == nil || space != 0) {
		return ErrPartitioned
	}
	if nilSetupEntity(e) {
		return errors.New("golem: CreateEntityWithSetup requires a non-nil entity")
	}
	if err := s.entitySetupAllowed(); err != nil {
		return err
	}
	if e.EntityID() == 0 {
		setter, ok := e.(registry.EntityIDSetter)
		if !ok {
			return errors.New("golem: entity has no ID and does not implement EntityIDSetter")
		}
		setter.SetEntityID(s.nextID())
	}
	var claim authority
	committed := false
	if s.Partitioned() {
		id := e.EntityID()
		if err = s.worker.claim(id); err != nil {
			return err
		}
		claim = s.gateway.authority(id)
		s.gateway.audiences.claim(id, claim.lifetime)
		defer func() {
			// A rollback or spawn callback can release and reuse the ID.
			if !committed {
				s.gateway.audiences.retire(id, claim.lifetime)
				s.gateway.owners.CompareAndDelete(id, claim)
			}
		}()
	}
	if binder, ok := e.(ServerBinder); ok {
		binder.BindServer(s)
	}
	if err := s.reg.AddProvisionalIn(space, e, owner...); err != nil {
		return err
	}
	id := e.EntityID()
	var rollback func() error
	defer func() {
		if !committed {
			err = errors.Join(err, s.rollbackEntitySetup(e, id))
			if rollback != nil {
				err = errors.Join(err, rollback())
			}
		}
	}()
	s.registerCollider(e)
	if setup != nil {
		rollback, err = setup(e)
		if err != nil {
			return err
		}
	}
	if err = s.reg.CommitProvisional(id); err != nil {
		return err
	}
	committed = true
	if s.Partitioned() {
		s.interestMu.Lock()
		ownerID, _ := s.reg.Owner(id)
		claim.control.set(ownerID)
		s.interestMu.Unlock()
	}
	registry.NotifySpawn(e)
	return nil
}

func (s *Server) entitySetupAllowed() error {
	s.lifeMu.Lock()
	stopping := s.life == lifecycleStopping || s.life == lifecycleStopped
	s.lifeMu.Unlock()
	if stopping {
		return ErrServerNotRunning
	}
	if s.transferring || s.simulatingSpaces {
		return fmt.Errorf("golem: entity setup is unavailable while spaces simulate or transfer: %w", p.ErrBusy)
	}
	return s.servicesQuiescent("entity setup")
}

func (s *Server) rollbackEntitySetup(e Entity, id int64) error {
	rt := s.runtimeOf(id)
	err := rt.phys().detachEntity(id)
	if err != nil {
		rt.physics.fault = err
	}
	rt.nav().detach(id)
	rt.unregisterCollider(e, id)
	s.reg.DiscardProvisional(id)
	return err
}

func nilSetupEntity(e Entity) bool {
	if e == nil {
		return true
	}
	v := reflect.ValueOf(e)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
