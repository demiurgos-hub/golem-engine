package golem

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/internal/netwire"
	"github.com/demiurgos-hub/webtransport-go"
)

// IDs, revisions and masks fit in a one-byte varint in this scenario.
// Two public values and a private value make a stale mask or view observable.
type parityEntity struct {
	slotTickEntity
	fields  [3]byte
	dirty   uint64
	padding int
}

func (e *parityEntity) change(mask uint64) {
	e.revision++
	e.dirty |= mask
	for i := range e.fields {
		if mask&(1<<i) != 0 {
			e.fields[i]++
		}
	}
	e.handle.Mark()
}

func (e *parityEntity) record(dst []byte, mask uint64) []byte {
	dst = append(dst, byte(e.id), byte(e.revision), byte(mask))
	for i, x := range e.fields {
		if mask&(1<<i) != 0 {
			dst = append(dst, x)
		}
	}
	return dst
}

func (e *parityEntity) compactRecord(dst []byte, mask uint64) []byte {
	if mask == 0 {
		return dst
	}
	return append(e.record(dst, mask), make([]byte, e.padding)...)
}

func (e *parityEntity) takeMask() uint64 {
	e.flushMask, e.dirty = e.dirty, 0
	return e.flushMask
}
func (e *parityEntity) FlushUpdate() ([]byte, error) { return e.MarshalDeltaMask(e.takeMask()) }
func (e *parityEntity) MarshalDeltaMask(mask uint64) ([]byte, error) {
	if mask == 0 {
		return nil, nil
	}
	return e.record([]byte{'D'}, mask), nil
}
func (e *parityEntity) MarshalCompactDeltaMask(mask uint64) ([]byte, error) {
	return e.compactRecord(nil, mask), nil
}
func (e *parityEntity) FullUpdate() ([]byte, error)              { return e.record([]byte{'F'}, 7), nil }
func (e *parityEntity) PublicFullUpdate() ([]byte, error)        { return e.record([]byte{'F'}, 3), nil }
func (e *parityEntity) PublicReplicationMask(mask uint64) uint64 { return mask & 3 }
func (e *parityEntity) BumpStateRevision()                       { e.revision++ }

type parityDirect struct {
	*parityEntity
	flushes int
}

func (e *parityDirect) Golem_DirectFlushSelf() any { return e }
func (e *parityDirect) Golem_AppendCompactFlushUpdate(dst []byte, h *DirtyHandle) ([]byte, uint64, error) {
	e.flushes++
	mask := e.takeMask()
	if mask == 0 && h != nil {
		h.ClearQueued()
	}
	return e.compactRecord(dst, mask), mask, nil
}
func (e *parityDirect) Golem_AppendCompactDeltaMask(dst []byte, mask uint64) ([]byte, error) {
	return e.compactRecord(dst, mask), nil
}

type parityPeer struct {
	id        int64
	peer      *webtransport.Session
	stream    io.Reader
	window    netwire.SequenceWindow
	held      *netwire.ACK
	state     map[byte][3]byte
	revisions map[byte]byte
}

func (p *parityPeer) ack(t *testing.T, ack netwire.ACK) {
	t.Helper()
	buf, err := netwire.EncodePacketInto(nil, netwire.Packet{Flags: netwire.FlagACKOnly, ACK: ack})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.peer.SendDatagram(buf); err != nil {
		t.Fatal(err)
	}
}

// The reliable marker delimits a pass even when a session receives no updates.
func (p *parityPeer) receive(t *testing.T, s *Server, packets int, drop bool) ([][]byte, [][]byte) {
	t.Helper()
	if err := s.listener.SendBatch(p.id, [][]byte{s.listener.Wrap([]byte("end"))}); err != nil {
		t.Fatal(err)
	}
	var stream, records [][]byte
	for {
		frame := mustReadReliableFrame(t, p.stream)
		if bytes.Equal(frame, defaultRefreshMarker) {
			sendRefreshAck(t, s, p.id, p.stream)
			continue
		}
		batch := decodeWrappedEntityBatch(t, frame)
		if len(batch) == 1 && string(batch[0]) == "end" {
			break
		}
		stream = append(stream, batch...)
	}
	for range packets {
		packet, err := netwire.DecodePacket(receiveReplicationDatagram(t, p.peer))
		if err != nil || packet.Lane != netwire.LaneEventualState {
			t.Fatalf("expected state packet: lane=%d err=%v", packet.Lane, err)
		}
		if drop {
			p.held = &netwire.ACK{Sequence: packet.Sequence}
			continue
		}
		if !p.window.Accept(packet.Sequence) {
			t.Fatalf("unexpected duplicate packet %d", packet.Sequence)
		}
		for payload := packet.Payload; len(payload) > 0; {
			if len(payload) < 4 {
				t.Fatal("truncated record length")
			}
			n := int(binary.BigEndian.Uint32(payload))
			if n < 3 || n > len(payload)-4 {
				t.Fatalf("bad record size %d", n)
			}
			records = append(records, payload[4:4+n])
			payload = payload[4+n:]
		}
	}
	if packets > 0 && !drop {
		p.ack(t, p.window.Snapshot())
		if p.held != nil {
			// A delayed ACK for the skipped packet arrives after its loss was reported.
			p.ack(t, *p.held)
			p.held = nil
		}
	}
	return stream, records
}

func (p *parityPeer) apply(t *testing.T, s *Server, kind byte, data []byte, owner bool) string {
	t.Helper()
	if len(data) < 3 {
		t.Fatalf("truncated record: %x", data)
	}
	id, rev, mask := data[0], data[1], data[2]
	if e, live := s.Get(int64(id)); live && uint64(rev) != e.(interface{ StateRevision() uint64 }).StateRevision() {
		t.Fatalf("entity %d sent stale or future revision %d", id, rev)
	}
	if rev < p.revisions[id] {
		t.Fatalf("entity %d revision regressed from %d to %d", id, p.revisions[id], rev)
	}
	p.revisions[id] = rev
	values, known := p.state[id]
	if kind == 'R' {
		if !known || mask != 0 {
			t.Fatalf("bad removal: %x", data)
		}
		delete(p.state, id)
	} else {
		if kind == 'F' {
			values = [3]byte{}
		} else if !known {
			t.Fatalf("delta for unknown entity %d", id)
		}
		if mask == 0 || mask > 7 || mask&4 != 0 && !(owner && id == 1) {
			t.Fatalf("invalid or private mask %d for entity %d", mask, id)
		}
		rest := data[3:]
		for i := range values {
			if mask&(1<<i) == 0 {
				continue
			}
			if len(rest) == 0 {
				t.Fatal("missing field")
			}
			values[i], rest = rest[0], rest[1:]
		}
		if !bytes.Equal(rest, make([]byte, len(rest))) {
			t.Fatalf("unexpected trailing data for %d", id)
		}
		p.state[id] = values
	}
	return fmt.Sprintf("%c/%d/%d/%d/%v", kind, id, rev, mask, values)
}

func TestWebTransportReplicationEquivalence(t *testing.T) {
	reference := runReplicationScenario(t, "ordinary")
	for _, mode := range []string{"compact", "observed"} {
		t.Run(mode, func(t *testing.T) {
			got := runReplicationScenario(t, mode)
			if !slices.Equal(reference, got) {
				t.Fatalf("decoded recipient records differ\nordinary %v\n%s %v", reference, mode, got)
			}
		})
	}
}

func runReplicationScenario(t *testing.T, mode string) []string {
	s, first, r1, id1 := replicationTestPeer(t, 8)
	second, r2, id2 := dialReplicationPeer(t, s)
	peers := []parityPeer{{id: id1, peer: first, stream: r1}, {id: id2, peer: second, stream: r2}}
	for i := range peers {
		p := &peers[i]
		p.state = make(map[byte][3]byte)
		p.revisions = make(map[byte]byte)
		s.AssignFOI(p.id, 1, 10, 1)
	}
	s.SetRemovalSerializer(func(id int64, rev uint64) ([]byte, error) { return []byte{'R', byte(id), byte(rev), 0}, nil })
	observed := 0
	switch mode {
	case "ordinary":
		s.OnUpdates(func([][]byte) {})
	case "observed":
		defer s.ObserveReplication(func(f ReplicationFrame) { observed += len(f.Changed) })()
	}
	spawn := func(id int64, rev uint64, owner int64) *parityDirect {
		e := &parityEntity{slotTickEntity: slotTickEntity{interestTickEntity: interestTickEntity{id: id, revision: rev}}, fields: [3]byte{byte(rev), byte(id), 201}}
		direct := &parityDirect{parityEntity: e}
		var concrete Entity = direct
		if id == 3 { // an older entity without a direct compact encoder
			concrete = e
		}
		if err := s.CreateEntity(concrete, owner); err != nil {
			t.Fatal(err)
		}
		return direct
	}
	owner := id1
	a, b, c, d := spawn(1, 1, owner), spawn(2, 1, 0), spawn(3, 1, 0), spawn(4, 1, 0)
	var transcript []string
	step := func(name string, packetCounts [2]int, drop bool, converged bool) {
		t.Helper()
		if err := s.runInterestTick(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n := s.ReplicationStats().DatagramWirePayloads; n != packetCounts[0]+packetCounts[1] {
			t.Fatalf("%s: queued %d datagrams, want %v", name, n, packetCounts)
		}
		for i := range peers {
			p := &peers[i]
			reliable, datagrams := p.receive(t, s, packetCounts[i], drop)
			var records []string
			for _, frame := range reliable {
				if len(frame) == 0 || !bytes.ContainsRune([]byte("FDR"), rune(frame[0])) {
					t.Fatalf("%s: bad stream frame %x", name, frame)
				}
				records = append(records, p.apply(t, s, frame[0], frame[1:], p.id == owner))
			}
			for _, frame := range datagrams {
				records = append(records, p.apply(t, s, 'C', frame, p.id == owner))
			}
			slices.Sort(records)
			transcript = append(transcript, fmt.Sprintf("%s peer %d: %v", name, i, records))
			if !converged {
				continue
			}
			for _, e := range []*parityDirect{a, b, c, d} {
				id := byte(e.id)
				got, known := p.state[id]
				if _, live := s.Get(e.id); !live || e.x > 11 {
					if known {
						t.Fatalf("%s: stale entity %d", name, id)
					}
					continue
				}
				want := e.fields
				if e.id != 1 || owner != p.id {
					want[2] = 0
				}
				if !known || got != want {
					t.Fatalf("%s peer %d entity %d has %v, want %v", name, i, id, got, want)
				}
			}
		}
		if !drop && packetCounts != [2]int{} {
			deadline := time.Now().Add(3 * time.Second)
			for {
				s.drainMessages()
				if s.eventualTrackers[id1].inFlightCount() == 0 && s.eventualTrackers[id2].inFlightCount() == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s: ACK inbox did not drain", name)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
	none, one := [2]int{}, [2]int{1, 1}
	step("spawn", none, false, true)
	a.change(1)
	b.change(2)
	c.change(1)
	step("public", one, false, true)
	a.padding, b.padding, d.padding = 660, 660, 1300
	a.change(5)
	b.change(1)
	c.change(2)
	d.change(1)
	step("split with legacy and stream fallback", [2]int{2, 2}, false, true)
	a.padding, b.padding, d.padding = 0, 0, 0
	a.change(4)
	step("private", [2]int{1, 0}, false, true)
	a.change(5)
	step("lost private and public", one, true, false)
	b.change(2)
	step("newer ACK with a gap", one, false, false)
	a.change(2)
	step("merged retry", one, false, true)
	owner = id2
	if !s.SetOwner(1, owner) {
		t.Fatal("transfer failed")
	}
	step("transfer", none, false, true)
	a.change(4)
	step("new owner", [2]int{0, 1}, false, true)
	owner = 0
	if !s.SetOwner(1, owner) {
		t.Fatal("revocation failed")
	}
	step("revoke", none, false, true)
	b.x = 50
	step("exit", none, false, true)
	b.x = 0
	step("reenter", none, false, true)
	c.change(1)
	step("lost before deletion", one, true, false)
	s.DeleteEntity(3)
	step("remove", none, false, true)
	c = spawn(3, 90, 0)
	step("reuse", none, false, true)
	c.change(2)
	step("late feedback after reuse", one, false, true)
	step("no stale retry", none, false, true)
	if (a.flushes > 0) != (mode != "ordinary") || mode == "observed" && observed == 0 {
		t.Fatalf("wrong path: direct flushes=%d observed=%d", a.flushes, observed)
	}
	return transcript
}
