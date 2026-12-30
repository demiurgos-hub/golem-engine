package golem

import (
	"testing"
	"testing/synctest"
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

func TestSessionBurstBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		a, b := ws[0], ws[1]
		n := 0
		for i := range 100 {
			sid := int64(i + 1)
			bindTestRoute(a, sid)
			if err := a.MoveSession(sid, b.id, func(w *Worker, s *Session, err error) {
				n++
				if w != b || err != nil || s.ID != int64(n) {
					t.Fatal(n, s.ID, err)
				}
				time.Sleep(1200 * time.Microsecond)
			}); err != nil {
				t.Fatal(err)
			}
		}
		a.publishSessions()
		if len(a.sessionIDs()) != 100 || len(b.sessionIDs()) != 0 {
			t.Fatal("missing transit broadcasts")
		}
		started := time.Now()
		for range 20 {
			start := time.Now()
			prev := n
			if err := b.step(.02, 20*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			if n-prev != 5 {
				t.Fatal("unexpected admissions", n-prev)
			}
			time.Sleep(20*time.Millisecond - time.Since(start))
		}
		a.settleSessions(false)
		if time.Since(started) > time.Second || len(a.sessionIDs()) != 0 || len(b.sessionIDs()) != 100 || a.gateway.moving.Load() != 0 {
			t.Fatal("failed to drain")
		}
	})
}
