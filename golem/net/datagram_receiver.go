package net

import (
	"fmt"
	"time"

	"github.com/demiurgos-hub/golem-engine/internal/netwire"
)

func (p *datagramProtocolState) handleIncoming(now time.Time, data []byte) ([]datagramDelivery, bool, error) {
	return p.handleIncomingInto(now, data, nil)
}

func (p *datagramProtocolState) handleIncomingInto(now time.Time, data []byte, dst []datagramDelivery) ([]datagramDelivery, bool, error) {
	dst = dst[:0]
	packet, err := decodeDatagramPacket(data)
	if err != nil {
		return dst, false, err
	}
	p.inboundPackets++
	ackedChanged, err := p.applyPeerAcks(packet.ACK.Sequence, packet.ACK.Mask, now)
	if err != nil {
		return dst, false, err
	}
	if packet.Flags&datagramFlagAckOnly != 0 {
		p.inboundAckOnly++
		return dst, ackedChanged, nil
	}
	accepted := p.recvPackets.Accept(packet.Sequence)
	if accepted && !p.ackDirty {
		p.ackDirty = true
		p.ackDueAt = now.Add(datagramAckCoalesceDelay)
	}
	if !accepted {
		return dst, ackedChanged || accepted, nil
	}
	switch packet.Lane {
	case datagramLaneUnreliable:
		dst = append(dst, datagramDelivery{lane: datagramLaneUnreliable, data: append([]byte(nil), packet.Payload...)})
		return dst, true, nil
	case datagramLaneReliableUnordered:
		if !p.recvReliableMsgs.Accept(packet.MessageID) {
			frontierDuplicate.Add(1)
			return dst, true, nil
		}
		frontierNew.Add(1)
		dst = append(dst, datagramDelivery{lane: datagramLaneReliableUnordered, data: append([]byte(nil), packet.Payload...)})
		return dst, true, nil
	case datagramLaneReliableOrdered:
		deliveries := p.orderedRecv.AcceptCopy(packet.OrderedSequence, packet.Payload, now, netwire.KeepFirst)
		if len(deliveries) == 0 {
			return dst, true, nil
		}
		for _, payload := range deliveries {
			dst = append(dst, datagramDelivery{lane: datagramLaneReliableOrdered, data: payload})
		}
		return dst, true, nil
	case datagramLaneEventualState:
		dst = append(dst, datagramDelivery{lane: datagramLaneEventualState, data: append([]byte(nil), packet.Payload...)})
		return dst, true, nil
	default:
		return dst, true, fmt.Errorf("%w: %d", errDatagramUnknownLane, packet.Lane)
	}
}

func (p *datagramProtocolState) checkOrderedGap(now time.Time) error {
	if gap := p.orderedRecv.GapSince(); !gap.IsZero() && now.Sub(gap) > datagramReliableOrderedGapTimeout {
		return errReliableOrderedDatagramGap
	}
	return nil
}

func seqGreater(a, b uint16) bool { return netwire.Newer(a, b) }
