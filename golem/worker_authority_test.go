package golem

import (
	"sync"
	"testing"
)

func TestPartitionAuthorityBatchPublication(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	g := a.gateway
	const size = 32
	for id := int64(1); id <= size; id++ {
		if err := a.claim(id); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			first := g.authority(1)
			last := g.authority(size)
			// Reads may straddle a transfer. Generations never repeat, so if
			// the first stayed constant the last must belong to the same group.
			if first.generation == g.authority(1).generation && first.worker != last.worker {
				t.Errorf("authority published piecemeal")
				return
			}
		}
	})
	for range 100 {
		changes := make([]authorityChange, size)
		for i := range changes {
			id := int64(i + 1)
			changes[i] = b.nextAuthority(id, g.authority(id), Point{})
		}
		g.publishAuthority(changes)
		for _, c := range changes {
			if !c.previous.revoked.Load() || c.next.revoked.Load() || c.previous.lifetime != c.next.lifetime || c.next.generation <= c.previous.generation || g.authority(c.id) != c.next {
				t.Errorf("bad generation for %d", c.id)
			}
		}
		a, b = b, a
	}
	close(stop)
	wg.Wait()
	a.forget(1)
	if g.authority(2).revoked.Load() {
		t.Fatal("one deletion revoked a sibling")
	}
}
