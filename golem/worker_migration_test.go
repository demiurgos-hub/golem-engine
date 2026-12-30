package golem

import (
	"testing"
	"time"
)

func TestMigrationQueue(t *testing.T) {
	var q migrationQueue
	for range maxTransfers {
		if !q.reserve() {
			t.Fatal("early refusal")
		}
	}
	if q.reserve() {
		t.Fatal("unbounded admission")
	}
	for i := range 6 {
		q.publish(&migration{id: uint64(i + 1), lane: migrationLane{WorkerID(i / 2), loginMove}})
	}
	for _, id := range []uint64{1, 3, 5, 2, 4, 6} {
		m := q.claim()
		if m.id != id || q.recall(m, ErrAuthority) {
			t.Fatal(id)
		}
		m.resolve(nil)
		if m.status() != landed {
			t.Fatal(m.status())
		}
	}
	if q.claim() != nil {
		t.Fatal("duplicate claim")
	}
}
func TestMigrationRecallRace(t *testing.T) {
	for range 100 {
		var q migrationQueue
		m := &migration{started: time.Now()}
		q.publish(m)
		done := make(chan *migration, 1)
		go func() { done <- q.claim() }()
		if q.recall(m, ErrAuthority) == (<-done != nil) || q.claim() != nil {
			t.Fatal("ownership split")
		}
	}
}
