package registry

import (
	"fmt"
	"reflect"
	"sync"
)

// AddProvisional reserves an identity for setup without publishing the entity.
// Get and Owner can resolve it, but enumeration, ticking, snapshots and lifecycle
// output exclude it until CommitProvisional. An optional owner matches AddOwned.
func (r *Registry) AddProvisional(e Entity, owner ...int64) error {
	return r.AddProvisionalIn(0, e, owner...)
}

// AddProvisionalIn is AddProvisional with the entity placed in space. Space
// resolves the prepared entity and CommitProvisional publishes it there.
func (r *Registry) AddProvisionalIn(space SpaceID, e Entity, owner ...int64) error {
	if len(owner) > 1 {
		return fmt.Errorf("registry: expected at most one provisional owner")
	}
	if nilEntity(e) || e.EntityID() <= 0 {
		return fmt.Errorf("registry: provisional entity requires a positive identity")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id := e.EntityID()
	if r.entities[id] != nil || r.provisional[id] != nil {
		return fmt.Errorf("entity %d already registered or being prepared", id)
	}
	r.provisional[id] = e
	if len(owner) == 1 {
		r.owners[id] = owner[0]
	}
	r.setSpaceLocked(id, space)
	r.assignIncarnationLocked(id)
	return nil
}

// CommitProvisional publishes the specified prepared entities atomically and
// queues their full spawn states, keeping their incarnations. It does not call
// OnSpawn. Invalid or changed
// identities leave every entry provisional and all lifecycle queues unchanged.
func (r *Registry) CommitProvisional(ids ...int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.validateProvisionalLocked(ids); err != nil {
		return err
	}
	r.publishProvisionalLocked(ids)
	return nil
}

// ProvisionalBatch identifies prepared entities on one registry.
type ProvisionalBatch struct {
	Registry *Registry
	IDs      []int64
}

// Only multi-registry commits acquire more than one registry lock. Serialize
// their lock acquisition so callers can supply registries in any order.
var batchCommitMu sync.Mutex

// CommitProvisionalBatches publishes all prepared batches without hooks, or
// leaves all of them provisional if any identity fails validation.
func CommitProvisionalBatches(batches []ProvisionalBatch) error {
	batchCommitMu.Lock()
	defer batchCommitMu.Unlock()
	seen := make(map[*Registry]bool, len(batches))
	for _, b := range batches {
		r := b.Registry
		if r == nil || seen[r] {
			return fmt.Errorf("registry: nil or duplicate provisional registry")
		}
		seen[r] = true
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := r.validateProvisionalLocked(b.IDs); err != nil {
			return err
		}
	}
	for _, b := range batches {
		b.Registry.publishProvisionalLocked(b.IDs)
	}
	return nil
}

func (r *Registry) validateProvisionalLocked(ids []int64) error {
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		e := r.provisional[id]
		if seen[id] || e == nil || e.EntityID() != id || r.entities[id] != nil {
			return fmt.Errorf("registry: invalid provisional entity %d", id)
		}
		seen[id] = true
	}
	return nil
}
func (r *Registry) publishProvisionalLocked(ids []int64) {
	for _, id := range ids {
		e := r.provisional[id]
		delete(r.provisional, id)
		r.entities[id] = e
		r.trackPublishedLocked(id, e)
		r.spawned = append(r.spawned, e)
	}
}

// DiscardProvisional removes a prepared entity, its owner, space and
// incarnation without lifecycle hooks or replication output. Published entities are left unchanged.
func (r *Registry) DiscardProvisional(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.provisional[id]; ok {
		delete(r.provisional, id)
		delete(r.owners, id)
		delete(r.incarnation, id)
		r.setSpaceLocked(id, 0)
	}
}

func nilEntity(e Entity) bool {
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
