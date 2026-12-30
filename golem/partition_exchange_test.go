package golem

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

// Game-owned exchange admission example. A transfer remains outstanding from
// debit through the recipient's decision and a later source acknowledgement.
// Snapshotting and insertion are checked under the same lock as readiness.
type exchangeGame struct {
	mu                  sync.Mutex
	started             chan struct{}
	trades              []exchange
	bags                []int
	accepted, cancelled int
}
type exchange struct {
	state    int // 0 idle, 1 awaiting recipient, 2 committed, 3 cancelled
	sequence int
}

func newExchangeGame(n int) *exchangeGame {
	g := &exchangeGame{started: make(chan struct{}, 1), trades: make([]exchange, n), bags: make([]int, n)}
	for i := range g.bags {
		g.bags[i] = 10000
	}
	return g
}
func (g *exchangeGame) step(w *Worker) {
	i := int(w.ID())
	g.mu.Lock()
	defer g.mu.Unlock()
	outgoing := &g.trades[i]
	if outgoing.state >= 2 {
		if outgoing.state == 3 {
			g.bags[i]++
			g.cancelled++
		} else {
			g.accepted++
		}
		outgoing.state = 0
	}
	incoming := &g.trades[(i+len(g.bags)-1)%len(g.bags)]
	if incoming.state == 1 {
		if incoming.sequence%5 == 0 {
			incoming.state = 3
		} else {
			g.bags[i]++
			incoming.state = 2
		}
	}
	if outgoing.state == 0 && !w.Snapshotting() && g.bags[i] > 0 {
		g.bags[i]--
		outgoing.state = 1
		outgoing.sequence++
		select {
		case g.started <- struct{}{}:
		default:
		}
	}
}
func (g *exchangeGame) ready(SnapshotInfo) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, trade := range g.trades {
		if trade.state != 0 {
			return false, nil
		}
	}
	return true, nil
}

func TestPartitionExchangeConservation(t *testing.T) {
	for run := range 5 {
		t.Run(fmt.Sprint(run), func(t *testing.T) {
			s, err := NewPartitionedServer(ServerConfig{TickRate: 500, CellSize: 8, ReuseSnapshotRecords: run%2 == 0}, threeRegions())
			if err != nil {
				t.Fatal(err)
			}
			ws := s.Workers()
			g := newExchangeGame(len(ws))
			type staged struct {
				id  uint64
				bag int
			}
			saved := make([]staged, len(ws))
			for i, w := range ws {
				chest := &meshEntity{walkingEntity: person(int64(i+1), float64((i-1)*100))}
				if err := w.CreateEntity(chest); err != nil {
					t.Fatal(err)
				}
				w.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
				w.OnTick(func(_ float64, w *Worker) {
					g.step(w)
					// Swap between a game-owned bag and a persistent entity every tick.
					amount := 1 - 2*int((w.Tick()+uint64(run))%2)
					chest.private += amount
					chest.bump()
					g.bags[i] -= amount
				})
				w.OnSnapshotPrepare(g.ready)
				w.OnSnapshotCapture(func(c *SnapshotCapture) error {
					saved[i] = staged{c.ID, g.bags[i]}
					if i == 0 {
						return c.PutBlock("world", []byte("clock"))
					}
					return nil
				})
			}
			if err := ws[0].CreateEntity(&meshEntity{walkingEntity: person(9, -100)}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			done := make(chan error, 1)
			go func() { done <- s.Run(ctx) }()
			defer func() { cancel(); <-done }()
			for j := range 60 {
				select {
				case <-g.started:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				src := ws[j%3]
				target := TeleportTarget{Position: p.Vec3{X: float32(((j+1)%3 - 1) * 100)}}
				moved := make(chan error, 1)
				if err := src.Post(func(*Server) {
					if err := src.TeleportOnTick(9, target, func(_ *Worker, _ Entity, err error) { moved <- err }); err != nil {
						moved <- err
					}
				}); err != nil {
					t.Fatal(err)
				}
				id, data, err := s.CaptureSnapshotOnTickWithID(ctx, "fp")
				if err != nil {
					t.Fatal(err)
				}
				records, _, blocks, err := snapshot.DecodeAll(data, "fp", true)
				if err != nil || len(records) != 4 || string(blocks["world"]) != "clock" {
					t.Fatal(len(records), err)
				}
				total := 0
				for _, rec := range records {
					e, err := restoreMeshEntity(rec)
					if err != nil {
						t.Fatal(err)
					}
					total += e.(*meshEntity).private
				}
				for _, v := range saved {
					if v.id != id {
						t.Fatal("mixed generation", id, v.id)
					}
					total += v.bag
				}
				if total != 3*10000+4*777 {
					t.Fatalf("capture %d has %d goods", id, total)
				}
				select {
				case err := <-moved:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.accepted == 0 || g.cancelled == 0 {
				t.Fatal("missing exchange outcomes")
			}
			t.Logf("60/60 saves consistent, %d exchanges committed and %d cancelled", g.accepted, g.cancelled)
		})
	}
}
