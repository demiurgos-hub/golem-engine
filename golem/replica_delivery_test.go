package golem

import (
	"bytes"
	"fmt"
	"io"
	"testing"
	"time"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

func acknowledgeRefreshMarker(t *testing.T, s *Server, sid int64, stream io.Reader) {
	t.Helper()
	got := mustReadReliableFrame(t, stream)
	if !bytes.Equal(got, []byte{0x22, 0, 0x2a, 0}) {
		t.Fatalf("expected same-space receipt marker, got %x", got)
	}
	sendRefreshAck(t, s, sid, stream)
}

func sendRefreshAck(t *testing.T, s *Server, sid int64, stream io.Reader) {
	t.Helper()
	if _, err := stream.(io.Writer).Write(netwire.AppendFrame(nil, golemnet.ClientSpaceAckControlFrame(0))); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); s.eventualTrackers[sid].receiptPending; {
		s.drainMessages()
		if time.Now().After(deadline) {
			t.Fatal("refresh acknowledgement did not arrive")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReplicaFeedbackRetiredInBatch(t *testing.T) {
	workers := testWorkers(t)
	src, dst := workers[0], workers[1]
	const n = eventualRemovedPruneThreshold + 1
	changes := make([]eventualStateChange, n)
	for i := range changes {
		e := sampledActor()
		e.id = int64(i + 1)
		if err := src.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		changes[i] = eventualStateChange{id: e.id, mask: visibleField}
	}
	driveWorker(t, src)
	driveWorker(t, dst)
	tracker := dst.eventualTracker(1)
	token := dst.nextEventualStateToken()
	tracker.markSent(token, changes)
	for _, ch := range changes {
		tracker.markDirtyChange(ch)
		if !src.SetOwner(ch.id, 1) {
			t.Fatal("grant")
		}
	}
	driveWorker(t, src)
	if err := dst.receiveReplicas(); err != nil {
		t.Fatal(err)
	}
	if len(dst.eventualRemoved) != n || len(dst.eventualScratch.retiredReplicas) != 0 || tracker.hasDirty() {
		t.Fatalf("fences %d, pending %d, dirty %d", len(dst.eventualRemoved), len(dst.eventualScratch.retiredReplicas), len(tracker.dirtySet))
	}
	tracker.applySingleFeedback(golemnet.EventualStateDelivery{Token: token}, dst.reg, nil, dst.eventualRemoved)
	if tracker.hasDirty() || tracker.inFlightCount() != 0 {
		t.Fatal("pre-grant feedback escaped the batch")
	}
}

func TestReplicaDatagramDelivery(t *testing.T) {
	for _, callback := range []bool{false, true} {
		t.Run(fmt.Sprintf("callback=%t", callback), func(t *testing.T) {
			srv, err := NewPartitionedServer(ServerConfig{Addr: freeUDPAddr(t), DevSelfSignedCert: true, CellSize: 8}, threeRegions())
			if err != nil {
				t.Fatal(err)
			}
			startReplicationListener(t, srv)
			dst, src := srv.Workers()[0], srv.Workers()[1]
			if callback {
				dst.OnUpdates(func([][]byte) {})
			}
			peer, stream, sid := partitionPeer(t, dst)
			e := sampledActor()
			e.x = -49
			if err := src.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			if err := dst.AssignFOI(sid, e.id, 10, 0); err != nil {
				t.Fatal(err)
			}
			var fullBytes, compactBytes uint64
			full := func(want []byte) {
				t.Helper()
				frames := 1
				if fullBytes != 0 {
					frames++ // One control frame per refresh batch, none for initial visibility.
				}
				if stats := dst.ReplicationStats(); stats.StreamBatchedFrames != frames || stats.DatagramBatchedFrames != 0 {
					t.Fatalf("expected full state, got %+v", stats)
				}
				if got := mustReadReliableFrame(t, stream); !bytes.Equal(got, WrapEntityUpdate(want)) {
					t.Fatalf("full %q, want %q", got, want)
				}
				if frames == 2 {
					acknowledgeRefreshMarker(t, dst.Server, sid, stream)
				}
				fullBytes += uint64(len(WrapEntityUpdate(want)))
			}
			quiet := func() {
				t.Helper()
				if stats := dst.ReplicationStats(); stats.StreamBatchedFrames+stats.DatagramBatchedFrames != 0 {
					t.Fatalf("unexpected delivery %+v", stats)
				}
			}
			publish := func(mask uint64) {
				e.flushMask = mask
				e.revision++
				driveWorker(t, src)
			}
			step := func(mask uint64) {
				t.Helper()
				publish(mask)
				driveWorker(t, dst)
			}
			driveWorker(t, src)
			driveWorker(t, dst)
			full(e.publicFull)
			tracker := dst.eventualTrackers[sid]
			record := func(mask uint64) netwire.Packet {
				t.Helper()
				if stats := dst.ReplicationStats(); stats.StreamBatchedFrames != 0 || stats.DatagramBatchedFrames != 1 {
					t.Fatalf("expected one datagram record, got %+v", stats)
				}
				packet, err := netwire.DecodePacket(receiveReplicationDatagram(t, peer))
				if err != nil {
					t.Fatal(err)
				}
				want, _ := e.MarshalCompactDeltaMask(mask)
				if packet.Lane != netwire.LaneEventualState || !bytes.Equal(packet.Payload, golemnet.AppendCompactStateDatagramFrame(nil, want)) {
					t.Fatalf("wrong record %q, want %q", packet.Payload, want)
				}
				compactBytes += uint64(len(packet.Payload))
				changes, ok := tracker.inFlightChangesForToken(packet.StateToken)
				if !ok || len(changes) != 1 || changes[0].id != e.id || changes[0].mask != mask || changes[0].full {
					t.Fatalf("wrong ACK metadata: %+v", changes)
				}
				return packet
			}
			feedback := func(p netwire.Packet, delivered bool) {
				dst.enqueueEventualStateFeedback(srv.gateway.route(sid).session, []golemnet.EventualStateDelivery{{Token: p.StateToken, Delivered: delivered}})
			}
			step(visibleField)
			first := record(visibleField)
			ackAllPackets(t, peer, first.Sequence)
			for deadline := time.Now().Add(3 * time.Second); tracker.inFlightCount() != 0; {
				dst.drainMessages()
				if time.Now().After(deadline) {
					t.Fatal("wire ACK was not consumed")
				}
				time.Sleep(time.Millisecond)
			}
			if callback == (dst.compactTickGen != 0) {
				t.Fatal("wrong delivery path")
			}

			step(hiddenField)
			quiet()
			step(visibleField | hiddenField)
			lost := record(visibleField)
			feedback(lost, false)
			driveWorker(t, dst)
			retry := record(visibleField)
			if retry.StateToken <= lost.StateToken {
				t.Fatal("reused token")
			}
			feedback(lost, true)
			feedback(lost, false)
			driveWorker(t, dst)
			quiet()
			if tracker.inFlightCount() != 1 {
				t.Fatal("stale feedback retired a retry")
			}
			// Nothing public changed in the latest sample. Its compact bytes
			// cannot reconstruct the previously lost public field.
			feedback(retry, false)
			step(hiddenField)
			full(e.publicFull)
			if tracker.inFlightCount() != 0 || tracker.hasDirty() {
				t.Fatal("full recovery did not retire the loss")
			}
			step(hiddenField)
			quiet()

			// A coalesced public change must survive a later private-only sample.
			publish(visibleField)
			step(hiddenField)
			full(e.publicFull)
			publish(hiddenField)
			step(hiddenField)
			quiet()

			if !src.SetOwner(e.id, sid) {
				t.Fatal("grant")
			}
			step(hiddenField)
			full(e.full)
			step(hiddenField)
			private := record(hiddenField)
			if !src.SetOwner(e.id, 0) {
				t.Fatal("clear")
			}
			feedback(private, false)
			step(visibleField | hiddenField)
			full(e.publicFull)
			feedback(private, false)
			step(hiddenField)
			quiet()

			// Public and owner records have independent budgets, including
			// the length prefix. The public record fits exactly.
			budget := golemnet.EventualStateDatagramPayloadBudget()
			e.compact = bytes.Repeat([]byte("X"), budget+1)
			e.publicCompact = []byte{}
			header, _ := e.MarshalCompactDeltaMask(visibleField)
			e.publicCompact = bytes.Repeat([]byte("P"), budget-golemnet.CompactStateDatagramFramePayloadLen(header))
			step(visibleField | hiddenField)
			edge := record(visibleField)
			if len(edge.Payload) != budget {
				t.Fatalf("budget %d, got %d", budget, len(edge.Payload))
			}
			e.publicCompact = append(e.publicCompact, 'P')
			step(visibleField | hiddenField)
			full(e.publicFull)
			feedback(edge, false)
			driveWorker(t, dst)
			quiet()
			if tracker.inFlightCount() != 0 {
				t.Fatal("oversized full state left stale feedback")
			}

			// A loss for one field and a new, unrelated public field require
			// both values. Replaying only the latest record would lose one.
			e.publicCompact = []byte("public")
			step(visibleField)
			old := record(visibleField)
			feedback(old, false)
			step(visibleField << 1)
			full(e.publicFull)
			if tracker.hasDirty() || tracker.inFlightCount() != 0 {
				t.Fatal("unrepresentable loss left pending state")
			}

			// A same-mask update in flight already covers an older loss.
			step(visibleField)
			old = record(visibleField)
			step(visibleField)
			newer := record(visibleField)
			feedback(old, false)
			driveWorker(t, dst)
			quiet()
			feedback(newer, false)
			driveWorker(t, dst)
			record(visibleField)

			dst.storeEntityResync(sid, e.id)
			driveWorker(t, dst)
			full(e.publicFull)
			want := ReplicaStats{
				CompactRecords: 9, CompactBytes: compactBytes, FullRecords: 8, FullBytes: fullBytes,
				Initial: 1, Ownership: 2, Coalesced: 1, Oversized: 1, Recovery: 2, Resync: 1,
				LostRecords: 5, RetriedRecords: 2,
			}
			if got := dst.TakeReplicaStats(); got != want {
				t.Fatalf("delivery counters = %+v, want %+v", got, want)
			}
			if got := dst.TakeReplicaStats(); got != (ReplicaStats{}) {
				t.Fatalf("interval not reset: %+v", got)
			}
			before := src.Stats()
			got := src.TakeReplicaStats()
			if got.Merged != 2 || got.Samples != before.Updates || src.Stats() != before || got.CompactRecords+got.FullRecords != 0 {
				t.Fatalf("queue counters %+v, cumulative %+v", got, before)
			}
		})
	}
}

// Expose different subsets of the optional replication interfaces.
type legacyReplicaSource struct {
	Entity
	registry.OwnerScopedEntity
}

// TestReplicaFallbackViews verifies redaction even if a custom entity can
// supply only a public snapshot or cannot re-encode an arbitrary mask.
func TestReplicaFallbackViews(t *testing.T) {
	for _, kind := range []string{"legacy", "compactOnly", "noCompact"} {
		t.Run(kind, func(t *testing.T) {
			root, err := NewPartitionedServer(ServerConfig{Addr: freeUDPAddr(t), DevSelfSignedCert: true, CellSize: 8}, threeRegions())
			if err != nil {
				t.Fatal(err)
			}
			startReplicationListener(t, root)
			dst, src := root.Workers()[0], root.Workers()[1]
			_, stream, sid := partitionPeer(t, dst)
			e := sampledActor()
			e.x = -49
			legacy := legacyReplicaSource{e, e}
			var source Entity = legacy
			switch kind {
			case "compactOnly":
				source = struct {
					legacyReplicaSource
					registry.StateRevisioner
					registry.CompactReplicationDeltaEntity
				}{legacy, e, e}
			case "noCompact":
				source = struct {
					legacyReplicaSource
					registry.StateRevisioner
					registry.ReplicationDeltaEntity
				}{legacy, e, e}
			}
			if err := src.CreateEntity(source, 91); err != nil {
				t.Fatal(err)
			}
			if err := dst.AssignFOI(sid, e.id, 10, 0); err != nil {
				t.Fatal(err)
			}
			step := func() { driveWorker(t, src); driveWorker(t, dst) }
			step()
			_ = mustReadReliableFrame(t, stream)
			dst.TakeReplicaStats()
			e.flushMask = hiddenField
			e.revision++
			e.full = []byte("changed secret")
			step()
			if got := dst.TakeReplicaStats(); got != (ReplicaStats{}) {
				t.Fatalf("private activity sent: %+v", got)
			}
			e.flushMask = visibleField | hiddenField
			e.revision++
			e.full = []byte("changed public and private")
			e.publicFull = []byte("changed public")
			step()
			want := WrapEntityUpdate(e.publicFull)
			if got := mustReadReliableFrame(t, stream); !bytes.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
			if got := dst.TakeReplicaStats(); got != (ReplicaStats{Unsupported: 1, FullRecords: 1, FullBytes: uint64(len(want))}) {
				t.Fatal(got)
			}
		})
	}
}

// TestReplicaAuthorityRoundTrip checks feedback spanning replica → local →
// replica on the same connection, without moving the observing session.
func TestReplicaAuthorityRoundTrip(t *testing.T) {
	root, err := NewPartitionedServer(ServerConfig{Addr: freeUDPAddr(t), DevSelfSignedCert: true, CellSize: 8}, threeRegions())
	if err != nil {
		t.Fatal(err)
	}
	startReplicationListener(t, root)
	dst, src := root.Workers()[0], root.Workers()[1]
	peer, stream, sid := partitionPeer(t, dst)
	e := person(7, -49)
	if err := src.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	if err := dst.AssignFOI(sid, 7, 10, 0); err != nil {
		t.Fatal(err)
	}
	full := func() {
		t.Helper()
		want, _ := e.FullUpdate()
		if got := mustReadReliableFrame(t, stream); !bytes.Equal(got, WrapEntityUpdate(want)) {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	packet := func() netwire.Packet {
		t.Helper()
		pkt, err := netwire.DecodePacket(receiveReplicationDatagram(t, peer))
		if err != nil {
			t.Fatal(err)
		}
		return pkt
	}
	lost := func(pkt netwire.Packet) {
		dst.enqueueEventualStateFeedback(root.gateway.route(sid).session, []golemnet.EventualStateDelivery{{Token: pkt.StateToken}})
	}
	driveWorker(t, src)
	driveWorker(t, dst)
	full()
	first := dst.replicas[7].sample.Generation
	e.bump()
	driveWorker(t, src)
	driveWorker(t, dst)
	remote := packet()
	jump := src.Teleport(7, TeleportTarget{Position: p.Vec3{X: -51}})
	src.publishDepartures()
	driveWorker(t, dst)
	if err := <-jump; err != nil {
		t.Fatal(err)
	}
	full()
	acknowledgeRefreshMarker(t, dst.Server, sid, stream)
	lost(remote)
	e.bump()
	driveWorker(t, dst)
	local := packet()
	dst.TakeReplicaStats()
	jump = dst.Teleport(7, TeleportTarget{Position: p.Vec3{X: -49}})
	dst.publishDepartures()
	driveWorker(t, src)
	if err := <-jump; err != nil {
		t.Fatal(err)
	}
	lost(local)
	driveWorker(t, dst)
	full()
	acknowledgeRefreshMarker(t, dst.Server, sid, stream)
	if got := dst.TakeReplicaStats(); got.FullRecords != 1 || got.Authority != 1 || got.LostRecords+got.CompactRecords != 0 {
		t.Fatalf("previous authority contaminated replica recovery: %+v", got)
	}
	if dst.replicas[7].sample.Generation <= first || !dst.sessionKnowsEntity(sid, 7) {
		t.Fatal("lost authority transition or known membership")
	}
	e.bump()
	driveWorker(t, src)
	driveWorker(t, dst)
	current := packet()
	lost(remote)
	lost(local)
	driveWorker(t, dst)
	if dst.eventualTrackers[sid].inFlightCount() != 1 || dst.ReplicationStats().DatagramBatchedFrames != 0 {
		t.Fatal("obsolete loss revived old delivery")
	}
	lost(current)
	driveWorker(t, dst)
	retry := packet()
	if retry.StateToken <= current.StateToken || !bytes.Equal(retry.Payload, current.Payload) {
		t.Fatal("current loss was not retried")
	}
}
