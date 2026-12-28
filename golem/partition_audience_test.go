package golem

import (
	"fmt"
	"slices"
	"testing"
	"time"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

func audienceServer(t *testing.T, lane StateUpdateLane) *Server {
	t.Helper()
	cfg := ServerConfig{Addr: freeUDPAddr(t), DevSelfSignedCert: true, CellSize: 8, StateUpdateLane: lane}
	s, err := NewPartitionedServer(cfg, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range s.Workers() {
		w.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) {
			return []byte(fmt.Sprintf("gone:%d:%d", id, rev)), nil
		})
	}
	startReplicationListener(t, s)
	return s
}

func requireAudience(t *testing.T, root *Server, id int64, want ...int64) {
	t.Helper()
	check := func(s *Server) {
		t.Helper()
		if got := s.SessionsKnowing(id); !slices.Equal(got, want) {
			t.Fatalf("entity %d audience %v, want %v", id, got, want)
		} else if len(got) > 0 {
			got[0] = -1 // callers own their snapshots
		}
	}
	check(root)
	for _, w := range root.Workers() {
		check(w.Server)
	}
}

func TestPartitionAudienceVisibilityAndReuse(t *testing.T) {
	root := audienceServer(t, StateUpdateLaneDatagram)
	a, b := root.Workers()[0], root.Workers()[1]
	_, _, first := partitionPeer(t, a)
	_, _, second := partitionPeer(t, b)
	for _, e := range []*walkingEntity{person(1, -51), person(3, -52)} {
		if err := a.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.CreateEntity(person(2, -49)); err != nil {
		t.Fatal(err)
	}
	if err := a.AssignFOI(first, 1, 10, 2); err != nil {
		t.Fatal(err)
	}
	if err := b.AssignFOI(second, 2, 10, 2); err != nil {
		t.Fatal(err)
	}
	a.SetEntityVisibilityGroup(3, "team")
	a.JoinVisibilityGroup(first, "team")
	driveWorker(t, a)
	driveWorker(t, b)
	requireAudience(t, root, 3, first)
	b.JoinVisibilityGroup(second, "team")
	requireAudience(t, root, 3, first)
	driveWorker(t, b)
	requireAudience(t, root, 3, first, second)
	b.LeaveVisibilityGroup(second, "team")
	requireAudience(t, root, 3, first, second)
	driveWorker(t, b)
	requireAudience(t, root, 3, first)
	b.JoinVisibilityGroup(second, "team")
	driveWorker(t, b)

	// No intervening diff. The second session is within the old exit
	// margin, but outside the new entity's admission radius.
	a.DeleteEntity(3)
	requireAudience(t, root, 3)
	replacement := person(3, -60)
	if err := a.CreateEntity(replacement); err != nil {
		t.Fatal(err)
	}
	a.SetEntityVisibilityGroup(3, "")
	requireAudience(t, root, 3)
	driveWorker(t, a)
	requireAudience(t, root, 3, first)
	driveWorker(t, b)
	requireAudience(t, root, 3, first)
	replacement.SetPosition(-52, 0)
	driveWorker(t, a)
	driveWorker(t, b)
	requireAudience(t, root, 3, first, second)
	b.RemoveFOI(second)
	requireAudience(t, root, 3, first)
	if err := b.AssignFOI(second, 2, 10, 2); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, b) // ordinary RemoveFOI orphans take the general path
	requireAudience(t, root, 3, first, second)

	// A stale replica decision cannot add its audience to a replacement
	// published while the peer's grid was being scanned.
	b.RemoveFOI(second)
	if err := b.AssignFOI(second, 2, 10, 2); err != nil {
		t.Fatal(err)
	}
	b.interestMu.Lock()
	b.interest.UpdateGrid(b.reg)
	b.interest.ComputeDiffsInto(&b.diffArena, nil)
	a.DeleteEntity(3)
	if err := a.CreateEntity(person(3, -52)); err != nil {
		t.Fatal(err)
	}
	a.SetEntityVisibilityGroup(3, "private")
	b.endInterestPass(nil)
	b.audienceSpawnsQueued(second) // even if the old replica's batch succeeded
	b.commitAudienceEnters()
	b.diffArena.Reset()
	requireAudience(t, root, 3)
	driveWorker(t, a)
	driveWorker(t, b)
	requireAudience(t, root, 3)
	b.JoinVisibilityGroup(second, "private")
	driveWorker(t, b)
	requireAudience(t, root, 3, second)
}

type audienceAvatar struct {
	*walkingEntity
	enter func()
}

func (e *audienceAvatar) OnTriggerEnter(Entity) { e.enter() }

func acceptAudienceMove(t *testing.T, dst *Worker) {
	t.Helper()
	select {
	case h := <-dst.transfers:
		dst.pending[h] = true
		dst.acceptPending()
	case <-time.After(time.Second):
		t.Fatal("no transfer offer")
	}
}

func TestPartitionAudienceRapidHandoff(t *testing.T) {
	for _, lane := range []StateUpdateLane{StateUpdateLaneStream, StateUpdateLaneDatagram} {
		t.Run(string(lane), func(t *testing.T) {
			root := audienceServer(t, lane)
			a, b, c := root.Workers()[0], root.Workers()[1], root.Workers()[2]
			_, stream, sid := partitionPeer(t, a)
			route := root.gateway.route(sid)
			avatar := &audienceAvatar{walkingEntity: person(1, -51)}
			if err := a.SpawnAvatar(route.session, avatar, AvatarOptions{FOIRadius: 10, FOIMargin: 2}); err != nil {
				t.Fatal(err)
			}
			if err := a.CreateEntity(person(2, -55)); err != nil {
				t.Fatal(err)
			}
			for _, id := range []int64{3, 4} {
				if err := c.CreateEntity(person(id, 100)); err != nil {
					t.Fatal(err)
				}
			}
			a.JoinVisibilityGroup(sid, "team")
			c.SetEntityVisibilityGroup(3, "team")
			c.SetEntityVisibilityGroup(4, "private")
			driveWorker(t, a)
			driveWorker(t, b)
			_ = mustReadReliableFrame(t, stream)
			_ = mustReadReliableFrame(t, stream)
			event := func(w *Worker, name string) {
				requireAudience(t, root, 1, sid)
				requireAudience(t, root, 2, sid)
				requireAudience(t, root, 3)
				requireAudience(t, root, 4)
				for _, recipient := range w.SessionsKnowing(2) {
					if err := w.SendServerEvent(recipient, EventStream, []byte(name)); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, w := range root.Workers() {
				w.OnDeparture(func(Entity, WorkerID) { event(w, "departure") })
				w.OnArrival(func(Entity, WorkerID) { event(w, "arrival") })
			}
			c.OnMessage(func(_ *Session, data []byte) { event(c, string(data)) })
			avatar.enter = func() { event(c, "collision") }
			c.EnableContactEvents()
			c.OnTick(func(float64, *Worker) {
				event(c, "tick")
				c.dispatchContactEvents([]CollisionContact{{A: 1, B: 3}})
			})

			// Cross normally, reverse, then teleport to a non-neighbour.
			// No destination gets a replication pass until the final move.
			avatar.SetPosition(-49, 0)
			driveWorker(t, a)
			if lane == StateUpdateLaneStream {
				_ = mustReadReliableFrame(t, stream)
			}
			route.mu.Lock()
			route.queued = append(route.queued, pendingMsg{kind: msgMessage, sess: route.session, data: []byte("command")})
			route.notifyLocked()
			route.mu.Unlock()
			acceptAudienceMove(t, b)
			reverse := b.Teleport(1, TeleportTarget{Position: p.Vec3{X: -51}})
			acceptAudienceMove(t, a)
			if err := <-reverse; err != nil {
				t.Fatal(err)
			}
			far := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
			acceptAudienceMove(t, c)
			if err := <-far; err != nil {
				t.Fatal(err)
			}
			if _, ok := c.restoreKnown[sid][2]; !ok || c.foiOrphanKnown[sid][2] != 1 {
				t.Fatal("lost original surroundings or exit revision on second move")
			}
			driveWorker(t, c)
			for range 3 {
				expectStreamEvent(t, stream, "departure")
				expectStreamEvent(t, stream, "arrival")
			}
			for _, name := range []string{"command", "tick", "collision"} {
				expectStreamEvent(t, stream, name)
			}
			var delivered []string
			for range 3 {
				delivered = append(delivered, decodeServerTokens(t, mustReadReliableFrame(t, stream))...)
			}
			if !slices.Contains(delivered, "gone:2:1") || !slices.Contains(delivered, "full:3:1:0") {
				t.Fatalf("arrival frames %q", delivered)
			}
			requireAudience(t, root, 1, sid)
			requireAudience(t, root, 2)
			requireAudience(t, root, 3, sid)
			requireAudience(t, root, 4)
			if lane == StateUpdateLaneDatagram && c.compactTickGen == 0 {
				t.Fatal("arrival disabled compact replication")
			}
		})
	}
}

func TestPartitionAudienceConcurrentStreamDiff(t *testing.T) {
	root := audienceServer(t, StateUpdateLaneStream)
	src, dst := root.Workers()[0], root.Workers()[1]
	_, _, first := partitionPeer(t, src)
	_, _, second := partitionPeer(t, dst)
	if err := src.CreateEntity(person(1, -51)); err != nil {
		t.Fatal(err)
	}
	if err := src.AssignFOI(first, 1, 10, 0); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, src)
	if err := dst.AssignFOI(second, 1, 10, 0); err != nil {
		t.Fatal(err)
	}
	// All registered entities on the destination are direct reporters.
	// Enough stream routes exercise the concurrent grid and submission paths.
	const n = 300
	for i := range n {
		id := int64(i + 10)
		dst.routeSession(&sessionRoute{session: &Session{ID: id, Transport: golemnet.TransportWebSocket}})
		if err := dst.AssignFOI(id, 1, 10, 0); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	joined := make(chan struct{})
	defer func() {
		close(done)
		<-joined
	}()
	go func() {
		defer close(joined)
		for {
			select {
			case <-done:
				return
			default:
				if got := len(root.gateway.audiences.sessions(1)); got != 1 && got != n+2 {
					t.Errorf("partial audience of %d", got)
					return
				}
			}
		}
	}()
	driveWorker(t, dst)
	if dst.diffPass.slots == 0 || !dst.reg.AllDirectReporters() {
		t.Fatal("parallel diff not exercised")
	}
	requireAudience(t, root, 1, first, second) // listener filters synthetic IDs
	for i := range 12 {
		anchor := int64(1)
		if i%2 == 0 {
			anchor = 2
			if i == 0 {
				if err := src.CreateEntity(person(2, -64)); err != nil {
					t.Fatal(err)
				}
				driveWorker(t, src)
			}
		}
		for _, session := range dst.ordered {
			if err := dst.AssignFOI(session.ID, anchor, 10, 0); err != nil {
				t.Fatal(err)
			}
		}
		driveWorker(t, dst)
		if anchor == 1 {
			requireAudience(t, root, 1, first, second)
		} else {
			requireAudience(t, root, 1, first)
		}
	}
}

func TestPartitionAudienceDisconnectInTransit(t *testing.T) {
	root := audienceServer(t, StateUpdateLaneDatagram)
	a, b, c := root.Workers()[0], root.Workers()[1], root.Workers()[2]
	peer, _, sid := partitionPeer(t, a)
	_, _, spectator := partitionPeer(t, b)
	if err := a.SpawnAvatar(root.gateway.route(sid).session, person(1, -51), AvatarOptions{FOIRadius: 10}); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateEntity(person(2, -54)); err != nil {
		t.Fatal(err)
	}
	if err := b.AssignFOI(spectator, 2, 10, 0); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	driveWorker(t, b)
	move := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
	acceptAudienceMove(t, c)
	if err := <-move; err != nil {
		t.Fatal(err)
	}
	requireAudience(t, root, 1, sid, spectator)
	requireAudience(t, root, 2, sid, spectator)
	if err := peer.CloseWithError(0, ""); err != nil {
		t.Fatal(err)
	}
	waitForSessionIDs(t, root, 1)
	requireAudience(t, root, 2, spectator)
	// No destination replication yet. The disconnect must also purge the
	// held membership, even though the listener already filters this peer.
	c.drainMessages()
	if got := root.gateway.audiences.sessions(2); !slices.Equal(got, []int64{spectator}) {
		t.Fatalf("retained disconnected member %v", got)
	}
	if root.gateway.route(sid) != nil || len(c.restoreKnown)+len(c.foiOrphanKnown) != 0 {
		t.Fatal("retained pending session after disconnect")
	}
	requireAudience(t, root, 1)
}

func TestPartitionAudienceArrivalWithoutAnchor(t *testing.T) {
	for _, general := range []bool{false, true} {
		t.Run(fmt.Sprintf("general=%t", general), func(t *testing.T) {
			root := audienceServer(t, StateUpdateLaneStream)
			a, b := root.Workers()[0], root.Workers()[1]
			_, stream, sid := partitionPeer(t, a)
			if err := a.SpawnAvatar(root.gateway.route(sid).session, person(1, -51), AvatarOptions{FOIRadius: 10}); err != nil {
				t.Fatal(err)
			}
			if err := a.CreateEntity(person(2, -53)); err != nil {
				t.Fatal(err)
			}
			a.SetEntityVisibilityGroup(2, "team")
			a.JoinVisibilityGroup(sid, "team")
			driveWorker(t, a)
			driveWorker(t, b)
			_ = mustReadReliableFrame(t, stream)
			_ = mustReadReliableFrame(t, stream)
			if general {
				// An unrelated removed FOI forces the ordinary diff path.
				b.foiOrphanKnown[123] = map[int64]uint64{2: 1}
			}
			move := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: -49}})
			acceptAudienceMove(t, b)
			if err := <-move; err != nil {
				t.Fatal(err)
			}
			if err := b.AssignFOI(sid, 99, 10, 0); err != nil {
				t.Fatal(err)
			}
			b.LeaveVisibilityGroup(sid, "team")
			requireAudience(t, root, 2, sid)
			driveWorker(t, b)
			requireAudience(t, root, 1, sid)
			requireAudience(t, root, 2)
			got := decodeServerTokens(t, mustReadReliableFrame(t, stream))
			got = append(got, decodeServerTokens(t, mustReadReliableFrame(t, stream))...)
			full, _ := b.reg.Get(1)
			payload, _ := full.FullUpdate()
			if !slices.Equal(got, []string{string(payload), "gone:2:1"}) {
				t.Fatalf("arrival with missing anchor got %q", got)
			}
		})
	}
}
