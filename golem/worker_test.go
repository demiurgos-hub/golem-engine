package golem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

func testWorkers(t *testing.T) []*Worker {
	t.Helper()
	srv, err := NewPartitionedServer(ServerConfig{CellSize: 8}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range srv.Workers() {
		w.SetRemovalSerializer(func(int64, uint64) ([]byte, error) { return []byte("gone"), nil })
	}
	return srv.Workers()
}

func TestPartitionSurfaceNavigation(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	for _, w := range []*Worker{a, b} {
		if err := w.SetSurfaceNavigation(&navigationTestBackend{revision: 1}, NavigationConfig{}); err != nil {
			t.Fatal(err)
		}
	}
	e := &navigationTestEntity{id: 5, position: surface.Vec3{X: -51}}
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	cfg := transferNavConfig
	cfg.StagedPhysics = false
	if err := a.AttachNavigation(5, cfg); err != nil {
		t.Fatal(err)
	}
	goal := surface.Vec3{X: -40}
	if err := a.SetNavigationDestination(5, goal); err != nil {
		t.Fatal(err)
	}
	e.SetPosition3D(-49, 0, 0)
	if err := a.publish(); err != nil {
		t.Fatal(err)
	}
	acceptGroup(t, b)
	agent := b.navigation.agents[5]
	if agent == nil || !agent.needsPath || agent.state.Destination != goal || a.navigation.agents[5] != nil {
		t.Fatal("transfer did not replan on the destination")
	}
	c := workers[2]
	backend := &navigationTestBackend{revision: 1, project: func(pos surface.Vec3) bool { return pos.X >= 100 }}
	if err := c.SetSurfaceNavigation(backend, NavigationConfig{}); err != nil {
		t.Fatal(err)
	}
	jump := func(x float32) error {
		result := b.Teleport(5, TeleportTarget{Position: p.Vec3{X: x}})
		acceptGroup(t, c)
		return <-result
	}
	if err := jump(90); err == nil || e.position.X != -49 || b.navigation.agents[5] != agent || agent.state.Destination != goal {
		t.Fatal("unsupported landing changed source navigation", err)
	}
	if err := jump(100); err != nil {
		t.Fatal(err)
	}
	if arrived := c.navigation.agents[5]; arrived == nil || arrived.state.HasDestination || e.position.X != 100 || backend.releases.Load() != 2 {
		t.Fatal("teleport retained the previous route or a landing query")
	}
}

func TestPartitionDisconnectDuringHandoff(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[2]
	session := &Session{ID: 91}
	route := &sessionRoute{session: session}
	a.gateway.routes.Store(91, route)
	a.routeSession(route)
	e := person(1, -100)
	if err := a.SpawnAvatar(session, e, AvatarOptions{FOIRadius: 10}); err != nil {
		t.Fatal(err)
	}
	var events string
	b.OnMessage(func(_ *Session, buf []byte) { events += string(buf) })
	b.OnDisconnect(func(session *Session) {
		if avatar, ok := b.Avatar(session.ID); !ok || avatar != e {
			t.Error("avatar missing in disconnect")
		}
		events += "end"
	})
	result := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
	a.publishDepartures()
	route.queued = []pendingMsg{{kind: msgMessage, sess: session, data: []byte("input")}}
	route.closed = true
	driveWorker(t, b)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if events != "inputend" || e.removed != 1 || a.Len()+b.Len() != 0 || a.gateway.route(91) != nil {
		t.Fatal("lost input or avatar cleanup", events)
	}
}

func TestPartitionSlowPeer(t *testing.T) {
	workers := testWorkers(t)
	a, b, c := workers[0], workers[1], workers[2]
	e := person(1, -60)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	ch := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 5}})

	driveWorker(t, b)
	driveWorker(t, c)

	if c.Tick() != 1 || b.Tick() != 1 || len(a.outgoing) != 1 {
		t.Fatal("blocked by peer")
	}
	a.publishDepartures()
	driveWorker(t, b)
	a.settleEntities(false)
	if err := <-ch; err != nil {
		t.Fatal(err)
	}
	if a.Stats().Transfers != 1 {
		t.Fatal("retry not recorded")
	}
}

func TestPartitionOppositeCrossings(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	a.SetNavBackend(&navAgentBackend{reachable: true})
	b.SetNavBackend(&navAgentBackend{reachable: true})
	x, y := person(1, -51), person(2, -49)
	if err := a.CreateEntity(x); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateEntity(y); err != nil {
		t.Fatal(err)
	}
	path := &NavAgent{Speed: 5}
	path.Bind(x)
	if !path.SetDestination(a.Server, -30, 0) {
		t.Fatal("no path")
	}
	a.JoinVisibilityGroup(17, "party")
	a.SetEntityVisibilityGroup(1, "party")
	driveWorker(t, a)
	driveWorker(t, b)
	if b.visibility.Allows(17, 1) {
		t.Fatal("replica leaked across visibility group")
	}
	x.SetPosition(-49, 0)
	y.SetPosition(-51, 0)
	driveWorker(t, a)
	driveWorker(t, b)
	driveWorker(t, a)
	if x.srv != b.Server || y.srv != a.Server || x.spawned != 1 || y.spawned != 1 || x.removed+y.removed != 0 {
		t.Fatal("opposite handoff lost identity")
	}
	if !path.HasPath() || path.srv != b.Server {
		t.Fatal("missing route")
	}
	if err := <-b.Teleport(1, TeleportTarget{Position: p.Vec3{X: -5}}); err != nil || path.HasPath() {
		t.Fatal("teleport retained stale path", err)
	}
}

func TestPartitionBoundedQueues(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	e := person(1, -52)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4096; i++ {
		if refused, _ := b.inbox.offerBatch([]update{{id: int64(i + 2)}}); refused != 0 {
			t.Fatal("unexpected refusal")
		}
	}
	driveWorker(t, a)
	driveWorker(t, b)
	if a.Stats().Retries == 0 {
		t.Fatal("saturation ignored")
	}
	driveWorker(t, a)
	e.SetPosition(-54, 0)
	driveWorker(t, a)
	driveWorker(t, b)
	if v, ok := b.Replica(1); !ok || v.Position.X != -54 || a.Stats().Coalesced == 0 {
		t.Fatal("failed to restore newest state")
	}
	for i := 0; i < maxTransfers; i++ {
		if !b.arrivals.reserve() {
			t.Fatal("queue full")
		}
	}
	if err := <-a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 1}}); !errors.Is(err, ErrWorkerBusy) {
		t.Fatal("offer should fail immediately", err)
	}
	if a.AuthorityGeneration(1) == 0 {
		t.Fatal("lost authority")
	}
	b.arrivals.reserved.Store(0)
	ch := a.Teleport(1, TeleportTarget{Position: p.Vec3{X: 1}})
	a.DeleteEntity(1)
	if err := <-ch; !errors.Is(err, ErrAuthority) {
		t.Fatal("removed entity was transferred", err)
	}
	driveWorker(t, b)
	if b.Len() != 0 || len(b.replicas) > 0 {
		t.Fatal("stale registration")
	}
}

func TestReplicaDirectViews(t *testing.T) {
	r := &replica{dirty: true, sample: &sample{
		ReplicaView: ReplicaView{State: []byte("public")},
		full:        []byte("private"), delta: []byte("owner update"), publicDelta: []byte("visible update"),
	}}
	for _, v := range []struct {
		incremental   bool
		owner, public string
	}{
		{false, "private", "public"}, {true, "owner update", "visible update"},
	} {
		r.dirty, r.incremental = true, v.incremental
		raw, mask, err := r.Golem_AppendFlushUpdate(nil, nil)
		if err != nil || string(raw) != v.owner || r.PublicReplicationMask(mask) == mask {
			t.Fatal("missing separate views")
		}
		out, err := r.Golem_AppendDeltaMask(nil, r.PublicReplicationMask(mask))
		if err != nil || string(out) != v.public {
			t.Fatal("public encoding", string(out), err)
		}
	}
}

func TestReplicaPrivateChangeDoesNotResendPublicState(t *testing.T) {
	r := &replica{dirty: true, incremental: true, sample: &sample{
		ReplicaView: ReplicaView{State: []byte("public")},
		full:        []byte("private"), delta: []byte("secret"),
	}}
	dst, mask, err := r.Golem_AppendFlushUpdate(nil, nil)
	if err != nil || string(dst) != "secret" || r.PublicReplicationMask(mask) != 0 {
		t.Fatalf("private delta: %q, mask %d, err %v", dst, mask, err)
	}
	for pub, want := range map[bool]string{true: "public", false: "private"} {
		if got := string(r.Golem_AppendFullUpdate([]byte("+"), pub)); got != "+"+want {
			t.Errorf("public %t: %q", pub, got)
		}
	}
}

func TestReplicaPageOwnership(t *testing.T) {
	var w Worker
	// Simulate retained updates across page boundaries and a large message.
	var saved [][]byte
	for i := 1; i < 180; i++ {
		n := 31 + i
		if i == 25 {
			n = 10000
		}
		buf := w.replicaBuffer()
		for range n {
			buf = append(buf, byte(i))
		}
		saved = append(saved, w.sealReplica(buf))
	}
	for i, data := range saved {
		if len(data) != cap(data) {
			t.Fatal("byte slice exposes unpublished tail")
		}
		for _, v := range data {
			if int(v) != i+1 {
				t.Fatal("earlier message overwritten")
			}
		}
	}
}

func TestPartitionReplicaIteration(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	for id := int64(1); id <= 3; id++ {
		if err := a.CreateEntity(person(id, -55)); err != nil {
			t.Fatal(err)
		}
	}
	driveWorker(t, a)
	driveWorker(t, b)
	if views := slices.Collect(a.Replicas()); len(views) != 0 {
		t.Fatal("returned local authorities")
	}
	calls := 0
	for range b.Replicas() {
		calls++
		break
	}
	if calls != 1 {
		t.Fatalf("early exit visited %d replicas", calls)
	}
	found := make(map[int64]bool)
	for view := range b.Replicas() {
		want, ok := b.Replica(view.ID)
		if !ok || found[view.ID] || len(view.State) == 0 || !slices.Equal(view.State, want.State) {
			t.Fatal("invalid snapshot", view)
		}
		found[view.ID] = true
		view.State[0] ^= 0xff
		again, _ := b.Replica(view.ID)
		if !slices.Equal(again.State, want.State) {
			t.Fatal("view aliases live state")
		}
	}
	if len(found) != 3 {
		t.Fatal("missing remote entities")
	}
	a.DeleteEntity(2)
	driveWorker(t, b)
	if views := slices.Collect(b.Replicas()); len(views) != 2 || views[0].ID == 2 || views[1].ID == 2 {
		t.Fatal("retained a withdrawn entity")
	}
}

func TestPartitionReplicaRevocationAndReuse(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	const id = 16
	e := person(id, -55)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	driveWorker(t, b)
	before := b.replicas[id]
	old := before.sample
	e.SetPosition(-54, 0)
	driveWorker(t, a) // a stale update is in flight at deletion
	a.DeleteEntity(id)
	if !before.revoked.Load() {
		t.Fatal("deletion did not invalidate replicas")
	}
	driveWorker(t, b)
	if _, ok := b.Replica(id); ok {
		t.Fatal("received a stale update for a deleted actor")
	}
	if err := a.CreateEntity(person(id, -58)); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	driveWorker(t, b)
	b.inbox.offerBatch([]update{{id: id, generation: old.Generation, seq: old.Sequence + 1000, value: old}})
	driveWorker(t, b)
	if r, ok := b.Replica(id); !ok || r.Position.X != -58 || r.Generation <= old.Generation {
		t.Fatal("late packet replaced a new lifetime")
	}
}

func TestPartitionInteriorPublication(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	e := person(67, -100)
	if err := a.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	if a.published[67] != nil {
		t.Fatal("allocated publication for an interior entity")
	}
	e.SetPosition(-65, 0)
	driveWorker(t, a)
	driveWorker(t, b)
	if r, ok := b.Replica(67); !ok || r.Generation != a.AuthorityGeneration(67) {
		t.Fatal("missed boundary subscription")
	}
	e.SetPosition(-100, 0)
	driveWorker(t, a)
	driveWorker(t, b)
	if _, ok := b.Replica(67); ok || a.published[67] != nil {
		t.Fatal("departure retained subscription")
	}
	e.SetPosition(-49, 0)
	driveWorker(t, a)
	driveWorker(t, b)
	driveWorker(t, a)
	if r, ok := a.Replica(67); !ok || r.Generation != b.AuthorityGeneration(67) {
		t.Fatal("adoption reused an earlier generation")
	}
}

func TestPartitionRefreshOnlyIncomingSession(t *testing.T) {
	w := testWorkers(t)[0]
	w.config.StateUpdateLane = StateUpdateLaneStream
	for _, e := range []*walkingEntity{person(1, -100), person(2, -89), person(3, -114)} {
		if err := w.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
	}
	for _, sid := range []int64{11, 12} {
		if err := w.AssignFOI(sid, 1, 10, 2); err != nil {
			t.Fatal(err)
		}
	}
	w.interest.UpdateGrid(w.reg)
	w.interest.ComputeDiffsInto(&w.diffArena, nil)
	w.diffArena.Reset()
	w.interest.RemoveFOI(12)
	if err := w.AssignFOI(12, 1, 10, 2); err != nil {
		t.Fatal(err)
	}
	w.restoreKnown[12] = map[int64]struct{}{1: {}, 2: {}, 3: {}, 99: {}}
	w.foiOrphanKnown[12] = map[int64]uint64{1: 5, 2: 6, 3: 7, 99: 8}
	if !w.onlyWorkerArrivals() {
		t.Fatal("stream arrival would disable arena delivery")
	}
	w.config.StateUpdateLane = StateUpdateLaneDatagram
	if !w.onlyWorkerArrivals() {
		t.Fatal("datagram arrival would disable arena delivery")
	}
	w.foiOrphanKnown[11] = map[int64]uint64{1: 5}
	if w.onlyWorkerArrivals() {
		t.Fatal("ordinary FOI removal mistaken for an arrival")
	}
	delete(w.foiOrphanKnown, 11)
	w.interest.UpdateGrid(w.reg)
	w.interest.RestoreKnown(12, w.restoreKnown[12])
	a := &w.diffArena
	w.interest.ComputeDiffsInto(a, nil)
	revs := w.reconcileArrivalsLocked()
	regular, arrived := a.Sessions[0], a.Sessions[1]
	if regular.EnterStart != regular.EnterEnd || len(regular.StayedDirect)+int(regular.StayEnd-regular.StayStart) != 1 {
		t.Fatal("ordinary session refreshed")
	}
	if !slices.Equal(a.Entered[arrived.EnterStart:arrived.EnterEnd], []int64{1, 2}) ||
		!slices.Equal(a.Exited[arrived.ExitStart:arrived.ExitEnd], []int64{3, 99}) ||
		len(arrived.StayedDirect) != 0 || arrived.StayStart != arrived.StayEnd || revs[12][99] != 8 {
		t.Fatal("bad arrival refresh", a, revs)
	}
}

func TestPartitionDatagramArrival(t *testing.T) {
	for _, mode := range []string{"compact", "callback", "removed"} {
		t.Run(mode, func(t *testing.T) {
			callback := mode == "callback"
			cfg := ServerConfig{Addr: freeUDPAddr(t), DevSelfSignedCert: true, CellSize: 8, StateUpdateLane: StateUpdateLaneDatagram}
			srv, err := NewPartitionedServer(cfg, threeRegions())
			if err != nil {
				t.Fatal(err)
			}
			startReplicationListener(t, srv)
			src, dst := srv.Workers()[0], srv.Workers()[1]
			if callback {
				dst.OnUpdates(func([][]byte) {})
			}
			dst.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) {
				return []byte(fmt.Sprintf("removed:%d:%d", id, rev)), nil
			})

			// The listener assigns the two peers to consecutive Workers. The
			// test dialer consumes the connect messages so route them here.
			peer, stream, sid := dialReplicationPeer(t, src.Server)
			local, localStream, localID := dialReplicationPeer(t, dst.Server)
			r := srv.gateway.route(sid)
			src.routeSession(r)
			dst.routeSession(srv.gateway.route(localID))
			avatar, old, resident := person(1, -100), person(2, -101), person(3, 25)
			if err := src.SpawnAvatar(r.session, avatar, AvatarOptions{FOIRadius: 10}); err != nil {
				t.Fatal(err)
			}
			if err := src.CreateEntity(old); err != nil {
				t.Fatal(err)
			}
			if err := dst.CreateEntity(resident); err != nil {
				t.Fatal(err)
			}
			if err := dst.AssignFOI(localID, 3, 10, 0); err != nil {
				t.Fatal(err)
			}
			driveWorker(t, src)
			driveWorker(t, dst)
			_ = mustReadReliableFrame(t, stream)
			_ = mustReadReliableFrame(t, stream)
			_ = mustReadReliableFrame(t, localStream)

			avatar.bump()
			old.bump()
			driveWorker(t, src)
			before, err := netwire.DecodePacket(receiveReplicationDatagram(t, peer))
			if err != nil {
				t.Fatal(err)
			}
			tracker := src.eventualTrackers[sid]
			if tracker == nil || tracker.inFlightCount() == 0 {
				t.Fatal("expected outstanding pre-transfer data")
			}
			if callback {
				// Keep an older receipt in flight through the handoff.
				src.storeEntityResync(sid, old.id)
				driveWorker(t, src)
				_ = mustReadReliableFrame(t, stream)
				if got := mustReadReliableFrame(t, stream); !slices.Equal(got, defaultRefreshMarker) {
					t.Fatal("missing pre-transfer receipt")
				}
			}
			if mode == "removed" {
				src.RemoveFOI(sid)
				if err := src.AssignFOI(sid, avatar.id, 10, 0); err != nil {
					t.Fatal(err)
				}
			}
			generation := dst.compactTickGen
			resident.bump()
			result := src.Teleport(1, TeleportTarget{Position: p.Vec3{X: 0}})
			src.publishDepartures()
			driveWorker(t, dst)
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if !callback && dst.compactTickGen != generation+1 {
				t.Fatal("arrival bypassed compact replication for the whole Worker")
			}
			if len(dst.restoreKnown) != 0 || len(dst.foiOrphanKnown) != 0 || dst.diffPass.arrivals != nil {
				t.Fatal("retained arrival data")
			}
			if dst.eventualTrackers[sid] != tracker || tracker.inFlightCount() != 0 || tracker.hasDirty() {
				t.Fatal("refresh did not supersede the transferred datagrams")
			}
			full, _ := avatar.FullUpdate()
			want := []string{string(full), "removed:2:2"}
			for _, token := range want {
				if got := decodeServerTokens(t, mustReadReliableFrame(t, stream)); !slices.Equal(got, []string{token}) {
					t.Fatalf("arriving session got %q, want %q", got, token)
				}
			}
			frames := 3
			if callback {
				frames-- // still waiting for the pre-transfer receipt
			}
			if got := dst.ReplicationStats(); got.StreamBatchedFrames != frames || got.DatagramBatchedFrames != 1 {
				t.Fatalf("unexpected delivery on handoff: %+v", got)
			}
			_ = receiveReplicationDatagram(t, local)
			if callback {
				sendRefreshAck(t, dst.Server, sid, stream)
				if !tracker.needsStream(avatar.id, ^uint64(0)) {
					t.Fatal("pre-transfer receipt released the arrival refresh")
				}
				driveWorker(t, dst)
				// The first post-spawn flush still contains the landing pose.
				delta, _ := avatar.MarshalDeltaMask(1)
				if got := mustReadReliableFrame(t, stream); !slices.Equal(got, WrapEntityUpdate(delta)) {
					t.Fatal("landing delta escaped the receipt gate")
				}
			}
			acknowledgeRefreshMarker(t, dst.Server, sid, stream)

			// A loss reported after the refresh cannot revive the old view.
			// Loss of a newer delta must still cause a retry at the destination.
			avatar.bump()
			driveWorker(t, dst)
			after, err := netwire.DecodePacket(receiveReplicationDatagram(t, peer))
			if err != nil || after.StateToken <= before.StateToken {
				t.Fatalf("bad post-transfer token: %v, %v", after.StateToken, err)
			}
			dst.enqueueEventualStateFeedback(r.session, []golemnet.EventualStateDelivery{{Token: before.StateToken}})
			driveWorker(t, dst)
			if tracker.inFlightCount() != 1 || dst.ReplicationStats().DatagramBatchedFrames != 0 {
				t.Fatal("stale loss disturbed the current session")
			}
			dst.enqueueEventualStateFeedback(r.session, []golemnet.EventualStateDelivery{{Token: after.StateToken}})
			driveWorker(t, dst)
			retry, err := netwire.DecodePacket(receiveReplicationDatagram(t, peer))
			if err != nil || retry.StateToken <= after.StateToken || !slices.Equal(retry.Payload, after.Payload) {
				t.Fatalf("post-transfer loss did not retry the delta: %v, %v", retry, err)
			}
			dst.enqueueEventualStateFeedback(r.session, []golemnet.EventualStateDelivery{{Token: retry.StateToken, Delivered: true}})
			driveWorker(t, dst)
			if tracker.inFlightCount() != 0 || tracker.hasDirty() {
				t.Fatal("post-transfer ACK did not retire retry")
			}
		})
	}
}

func TestPartitionStreamPassJoined(t *testing.T) {
	w := testWorkers(t)[0]
	p := &w.streamPass
	for _, cancel := range []bool{true, false} {
		slab := w.acquireTickSlab()
		slab.buf = append(slab.buf, 42)
		const n = 301
		sessions := make([]Session, n)
		slab.RetainN(n)
		for i := range sessions {
			slab.frames = append(slab.frames, golemnet.SlabFrame{Len: 1})
			p.add(slab, &sessions[i], i, i+1)
		}
		slab.Release()
		if cancel {
			p.cancel()
			if refs := slab.refs.Load(); refs != 0 {
				t.Fatalf("aborted delivery kept %d references", refs)
			}
			continue
		}
		if err := w.publishWithStreams(); err != nil {
			t.Fatal(err)
		}
		if len(p.jobs) != 0 || p.slab != nil || slab.refs.Load() != n || p.stats.streamBatchedFrames != n || p.stats.streamWireMsgs != n {
			t.Fatal("incomplete stream pass")
		}
		for i := range sessions {
			if sessions[i].OutboundSnapshot(time.Now()).StreamBatchesQueued != 1 {
				t.Fatalf("session %d was not queued before tick end", i)
			}
		}
	}
}

func TestPartitionRejectsSharedBackend(t *testing.T) {
	workers := testWorkers(t)
	backend := &navAgentBackend{reachable: true}
	workers[0].SetNavBackend(backend)
	workers[1].SetNavBackend(backend)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := workers[0].gateway.root.Run(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shared service accepted: %v", err)
	}
}

func TestReplicaBatchOrderingAndPressure(t *testing.T) {
	q := newReplicaQueue()
	var batch [replicaBatchSize]update
	for first := range replicaLimit / replicaBatchSize {
		for i := range batch {
			batch[i] = update{id: int64(first*replicaBatchSize + i), generation: 1, seq: 10}
		}
		if refused, merged := q.offerBatch(batch[:]); refused|merged != 0 {
			t.Fatal("refusal or coalescing before capacity")
		}
	}
	for i := range batch {
		batch[i] = update{id: int64(i), generation: 2, seq: 1}
	}
	batch[0].generation = 1 // obsolete
	batch[1].id = replicaLimit
	batch[63].id = replicaLimit + 1
	want := uint64(1<<63 | 2)
	if refused, merged := q.offerBatch(batch[:]); refused != want || merged != ^want {
		t.Fatalf("refused %x, merged %x", refused, merged)
	}
	first := q.drain()
	if len(first) != replicaLimit || first[0].seq != 10 || first[2].generation != 2 || first[2].seq != 1 {
		t.Fatal("did not preserve the newest authority at capacity")
	}
	if refused, merged := q.offerBatch(batch[:]); refused|merged != 0 || first[1].id != 1 {
		t.Fatal("reuse corrupted the previous drain")
	}
	q.recycle(first)
	next := q.drain()
	if len(next) != replicaBatchSize || next[1].id != replicaLimit {
		t.Fatal("invalid drain after recycle")
	}
	q.recycle(next)
}

func TestReplicaPeerSetOverflow(t *testing.T) {
	var peers peerSet
	for _, id := range []WorkerID{0, 63, 64, 128} {
		peers.set(id, true)
	}
	for _, id := range []WorkerID{64, 0, 128, 63} {
		if !peers.has(id) || peers.empty() {
			t.Fatal("lost peer", id)
		}
		peers.set(id, false)
	}
	if !peers.empty() {
		t.Fatal("retained old peers")
	}
}

func TestPartitionConcurrentDiffAndStreamSubmission(t *testing.T) {
	w := testWorkers(t)[0]
	w.config.StateUpdateLane = StateUpdateLaneStream
	r := &replica{sample: &sample{
		ReplicaView: ReplicaView{ID: 1, Position: Point{X: -54}, State: []byte{8, 1}},
		full:        []byte{8, 1},
	}}
	if err := w.reg.AddWithoutSpawn(r); err != nil {
		t.Fatal(err)
	}
	const n = 300
	for i := range n {
		sid := int64(i + 10)
		w.routeSession(&sessionRoute{session: &Session{ID: sid, Transport: golemnet.TransportWebSocket}})
		if err := w.AssignFOI(sid, 1, 10, 2); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		w.config.SendServerTicks = i == 2
		w.tick++
		if i != 0 {
			r.dirty = true
			r.handle.Mark()
		}
		if err := w.runInterestTick(); err != nil {
			t.Fatal(err)
		}
		if len(w.audience.queued) != 0 || len(w.diffArena.Sessions) != 0 {
			t.Fatal("delivery did not finish the interest pass")
		}
		if i != 0 && w.streamPass.checkStamp != w.config.SendServerTicks {
			t.Fatal("parallel pass lost stamp policy")
		}
		if i != 0 && len(w.streamPass.jobs) != n {
			t.Fatalf("queued %d of %d steady submissions", len(w.streamPass.jobs), n)
		}
		if err := w.publishWithStreams(); err != nil {
			t.Fatal(err)
		}
		w.streamWakes.Flush()
		for _, route := range w.ordered {
			if depth := route.Session.OutboundSnapshot(time.Now()).StreamBatchesQueued; depth != i+1 {
				t.Fatalf("session %d: %d batches after pass %d", route.ID, depth, i+1)
			}
		}
	}
}

func TestPartitionRoutedInputSurvivesReversal(t *testing.T) {
	workers := testWorkers(t)
	a, b := workers[0], workers[1]
	var got []byte
	for _, w := range workers[:2] {
		w.OnMessage(func(_ *Session, data []byte) { got = append(got, byte('A'+w.id), data[0]) })
		w.OnDisconnect(func(*Session) { got = append(got, byte('A'+w.id), '!') })
	}
	s := &Session{ID: 8}
	r := &sessionRoute{session: s}
	a.gateway.routes.Store(s.ID, r)
	send := func(v byte) {
		r.mu.Lock()
		r.queued = append(r.queued, pendingMsg{kind: msgMessage, sess: s, data: []byte{v}})
		r.notifyLocked()
		r.mu.Unlock()
	}
	send('x') // before the connect event
	a.routeSession(r)
	a.drainRoutes()
	send('y')
	a.unroute(s.ID)
	b.routeSession(r)
	b.unroute(s.ID)
	a.routeSession(r)
	send('z')
	b.drainRoutes()
	a.drainRoutes()
	send('w')
	r.mu.Lock()
	r.closed = true
	r.notifyLocked()
	r.mu.Unlock()
	a.unroute(s.ID)
	b.routeSession(r)
	a.drainRoutes()
	b.drainRoutes()
	b.drainRoutes()
	if string(got) != "AxAyAzBwB!" || b.gateway.route(s.ID) != nil || len(b.ordered) != 0 || len(a.ordered) != 0 {
		t.Fatalf("routed events %q", got)
	}
}
