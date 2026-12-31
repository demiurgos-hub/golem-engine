package netwire

import "encoding/binary"

// MovementTrailerBytes is the low 32 bits of the batch tick. The high bit of
// the first length (impossible at the datagram MTU) distinguishes v1 from
// legacy records, even if a datagram overtakes the initial stream clock.
const MovementTrailerBytes = 4
const movementMarker = 0x8000

// MovementAge encodes age + 1. Zero means no sample. 65535 is a discontinuity.
func MovementAge(batch, sample uint64) uint16 {
	if sample == 0 || batch == 0 {
		return 0
	}
	if sample > batch || batch-sample >= 65534 {
		return 65535
	}
	return uint16(batch-sample) + 1
}

// SetMovementAge writes the high half of a compact record's length prefix.
func SetMovementAge(frame []byte, age uint16) { binary.BigEndian.PutUint16(frame, age) }

// FinishMovementBatch marks a nonempty batch and appends its wraparound tick.
func FinishMovementBatch(payload []byte, tick uint64) []byte {
	payload[2] |= movementMarker >> 8
	return binary.BigEndian.AppendUint32(payload, uint32(tick))
}

// SplitMovementBatch recognizes v1, leaving all legacy payloads untouched.
func SplitMovementBatch(payload []byte) (frames []byte, low uint32, timed bool) {
	if len(payload) < 8 || payload[2]&0x80 == 0 {
		return payload, 0, false
	}
	n := len(payload) - MovementTrailerBytes
	return payload[:n], binary.BigEndian.Uint32(payload[n:]), true
}

// NextMovementRecord borrows one frame, validating lengths before slicing.
func NextMovementRecord(frames []byte, first bool) (record, rest []byte, age uint16, ok bool) {
	if len(frames) < 4 {
		return
	}
	n := int(binary.BigEndian.Uint16(frames[2:]))
	if first {
		n &^= movementMarker
	}
	if n == 0 || n > len(frames)-4 {
		return
	}
	return frames[4 : 4+n], frames[4+n:], binary.BigEndian.Uint16(frames), true
}
