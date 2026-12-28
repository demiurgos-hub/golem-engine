package golem

import (
	"testing"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func TestHandoffStatsWindow(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	if err := a.CreateEntity(person(1, -60)); err != nil {
		t.Fatal(err)
	}
	done := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 5}})
	offer := <-b.transfers
	offer.start = time.Now().Add(-time.Minute)
	b.pending[offer] = true
	a.gate.Lock()
	b.acceptPending()
	a.gate.Unlock()
	if stats := a.TakeHandoffStats(); stats != (HandoffStats{}) {
		t.Fatalf("retry counted as completion: %+v", stats)
	}
	b.acceptPending()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	src, dst := a.TakeHandoffStats(), b.TakeHandoffStats()
	if src.Completed != 1 || src.MaxLatency != src.Latency || src.MaxLatency < time.Minute || src.Batches != 0 {
		t.Fatalf("source: %+v", src)
	}
	if dst.Completed != 0 || dst.Batches != 2 || dst.Processing < dst.MaxProcessing || dst.MaxProcessing <= 0 {
		t.Fatalf("destination: %+v", dst)
	}
	if a.TakeHandoffStats() != (HandoffStats{}) || b.TakeHandoffStats() != (HandoffStats{}) {
		t.Fatal("prior window leaked into idle window")
	}
	if a.Stats().MaxHandoff != src.MaxLatency || a.Stats().Transfers != 1 {
		t.Fatal("cumulative counters were reset")
	}
}
