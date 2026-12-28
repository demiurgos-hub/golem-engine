package host

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
)

type replicationProbe struct{ locatedProbe }

func (p *replicationProbe) IsGlobal() bool               { return false }
func (p *replicationProbe) FlushUpdate() ([]byte, error) { return []byte{1}, nil }

func TestAdminPartitionReplicationStats(t *testing.T) {
	srv, err := golem.NewPartitionedServer(golem.ServerConfig{TickRate: 60, CellSize: 2}, golem.PartitionConfig{
		Bounds: golem.Bounds{Min: golem.Point{X: -10, Y: -10}, Max: golem.Point{X: 10, Y: 10}},
		Sites:  []golem.Point{{X: -5}, {X: 5}}, WorkerFOI: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workers := srv.Workers()
	for i, w := range workers {
		if err := w.CreateEntity(&replicationProbe{locatedProbe{x: float32(i*10 - 5)}}); err != nil {
			t.Fatal(err)
		}
		// Hold distinct completed passes while reading both interfaces.
		w.OnTickEnd(func(tick uint64, _ time.Duration) {
			if tick == uint64(7-i*4) {
				<-ctx.Done()
			}
		})
	}
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	waitFor(t, "both Worker passes", func() bool {
		return workers[0].TickStats().Tick == 7 && workers[1].TickStats().Tick == 3
	})
	admin, _ := newTestAdmin(t, AdminOptions{Token: testToken}, srv)
	stats := serveAdmin(t, admin, http.MethodGet, "/stats", testToken)
	got := stats.body["replication"].(map[string]any)
	r := srv.ReplicationStats()
	if stats.status != http.StatusOK || r.LastTick != 3 || r.DeltasFlushed != 2 ||
		got["last_tick"] != float64(r.LastTick) || got["deltas_flushed"] != float64(r.DeltasFlushed) {
		t.Fatalf("parent %+v, /stats %s", r, stats.raw)
	}
}
