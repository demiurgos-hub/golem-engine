package pb

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
)

// Writer is a minimal protobuf wire-format encoder supporting the scalar
// types used by golem schemas. Methods are chainable.
type Writer struct {
	buf []byte
}

// NewWriter creates a Writer that appends encoded bytes to buf.
func NewWriter(buf []byte) Writer {
	return Writer{buf: buf}
}

// Reset replaces the Writer's backing buffer with buf.
func (w *Writer) Reset(buf []byte) *Writer {
	w.buf = buf
	return w
}

// Tag writes a field tag (field number + wire type).
func (w *Writer) Tag(field, wireType int) *Writer {
	return w.uvarint(uint64(field<<3 | wireType))
}

// Int32 encodes a signed 32-bit integer as a varint.
func (w *Writer) Int32(v int32) *Writer {
	return w.uvarint(uint64(v))
}

// Int64 encodes a signed 64-bit integer as a varint.
func (w *Writer) Int64(v int64) *Writer {
	return w.uvarint(uint64(v))
}

// Uint32 encodes an unsigned 32-bit integer as a varint.
func (w *Writer) Uint32(v uint32) *Writer {
	return w.uvarint(uint64(v))
}

// Uint64 encodes an unsigned 64-bit integer as a varint.
func (w *Writer) Uint64(v uint64) *Writer {
	return w.uvarint(v)
}

// Sint32 encodes a signed 32-bit integer using zigzag encoding.
func (w *Writer) Sint32(v int32) *Writer {
	return w.uvarint(uint64((uint32(v) << 1) ^ uint32(v>>31)))
}

// Sint64 encodes a signed 64-bit integer using zigzag encoding.
func (w *Writer) Sint64(v int64) *Writer {
	return w.uvarint(uint64(v<<1) ^ uint64(v>>63))
}

// Bool encodes a boolean as a single-byte varint (0 or 1).
func (w *Writer) Bool(v bool) *Writer {
	if v {
		w.buf = append(w.buf, 1)
	} else {
		w.buf = append(w.buf, 0)
	}
	return w
}

// Float32 encodes a 32-bit float in little-endian fixed format (wire type 5).
func (w *Writer) Float32(v float32) *Writer {
	w.buf = binary.LittleEndian.AppendUint32(w.buf, math.Float32bits(v))
	return w
}

// Float64 encodes a 64-bit float in little-endian fixed format (wire type 1).
func (w *Writer) Float64(v float64) *Writer {
	w.buf = binary.LittleEndian.AppendUint64(w.buf, math.Float64bits(v))
	return w
}

// String encodes a UTF-8 string as a length-delimited field.
func (w *Writer) String(v string) *Writer {
	w.uvarint(uint64(len(v)))
	w.buf = append(w.buf, v...)
	return w
}

// Bytes encodes a byte slice as a length-delimited field.
func (w *Writer) Bytes(v []byte) *Writer {
	w.uvarint(uint64(len(v)))
	w.buf = append(w.buf, v...)
	return w
}

// Raw appends pre-encoded bytes directly without any framing.
func (w *Writer) Raw(v []byte) *Writer {
	w.buf = append(w.buf, v...)
	return w
}

// Grow reserves room for at least n more bytes, so a writer whose output
// size is known does not reallocate while it encodes.
func (w *Writer) Grow(n int) *Writer {
	w.buf = slices.Grow(w.buf, n)
	return w
}

// Finish returns the encoded bytes.
func (w *Writer) Finish() []byte {
	return w.buf
}

func (w *Writer) uvarint(v uint64) *Writer {
	w.buf = AppendUvarint(w.buf, v)
	return w
}

// SizeUvarint returns the number of bytes required to encode v as a protobuf varint.
func SizeUvarint(v uint64) int {
	return 1 + (bits.Len64(v|1)-1)/7
}

// AppendUvarint appends v encoded as an unsigned protobuf varint to dst.
func AppendUvarint(dst []byte, v uint64) []byte {
	if v < 0x80 {
		return append(dst, byte(v))
	}
	for v > 0x7f {
		dst = append(dst, byte(v&0x7f)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

// AppendTag appends a protobuf field tag (field number + wire type) to dst.
func AppendTag(dst []byte, field, wireType int) []byte {
	return AppendUvarint(dst, uint64(field<<3|wireType))
}

// AppendInt32 appends a signed 32-bit integer encoded as a varint to dst.
func AppendInt32(dst []byte, v int32) []byte {
	return AppendUvarint(dst, uint64(v))
}

// AppendInt64 appends a signed 64-bit integer encoded as a varint to dst.
func AppendInt64(dst []byte, v int64) []byte {
	return AppendUvarint(dst, uint64(v))
}

// AppendUint32 appends an unsigned 32-bit integer encoded as a varint to dst.
func AppendUint32(dst []byte, v uint32) []byte {
	return AppendUvarint(dst, uint64(v))
}

// AppendUint64 appends an unsigned 64-bit integer encoded as a varint to dst.
func AppendUint64(dst []byte, v uint64) []byte {
	return AppendUvarint(dst, v)
}

// AppendSint32 appends a zigzag-encoded signed 32-bit integer to dst.
func AppendSint32(dst []byte, v int32) []byte {
	return AppendUvarint(dst, uint64((uint32(v)<<1)^uint32(v>>31)))
}

// AppendSint64 appends a zigzag-encoded signed 64-bit integer to dst.
func AppendSint64(dst []byte, v int64) []byte {
	return AppendUvarint(dst, uint64(v<<1)^uint64(v>>63))
}

// AppendBool appends a boolean encoded as a single-byte varint to dst.
func AppendBool(dst []byte, v bool) []byte {
	if v {
		return append(dst, 1)
	}
	return append(dst, 0)
}

// AppendFloat32 appends a 32-bit float in little-endian fixed format to dst.
func AppendFloat32(dst []byte, v float32) []byte {
	return binary.LittleEndian.AppendUint32(dst, math.Float32bits(v))
}

// AppendFloat64 appends a 64-bit float in little-endian fixed format to dst.
func AppendFloat64(dst []byte, v float64) []byte {
	return binary.LittleEndian.AppendUint64(dst, math.Float64bits(v))
}

// AppendString appends a length-delimited UTF-8 string to dst.
func AppendString(dst []byte, v string) []byte {
	dst = AppendUvarint(dst, uint64(len(v)))
	return append(dst, v...)
}

// AppendBytes appends a length-delimited byte slice to dst.
func AppendBytes(dst []byte, v []byte) []byte {
	dst = AppendUvarint(dst, uint64(len(v)))
	return append(dst, v...)
}

// AppendFramedMessage appends a length-delimited protobuf field (tag + varint
// length + payload) to dst.
func AppendFramedMessage(dst []byte, field int, payload []byte) []byte {
	dst = AppendTag(dst, field, 2)
	dst = AppendUvarint(dst, uint64(len(payload)))
	return append(dst, payload...)
}

// PatchFramedHeader patches a 2-byte reserved header [tag, 0] at dst[start:]
// written before appending a length-delimited payload into dst[start+2:]. For
// payloads < 128 bytes this writes a single byte in place with zero copies;
// larger payloads shift right to make room for the multi-byte varint length.
func PatchFramedHeader(dst []byte, start int, field int) []byte {
	payloadLen := len(dst) - (start + 2)
	tag := uint64(field<<3 | 2)
	if tag < 0x80 && payloadLen < 0x80 {
		dst[start] = byte(tag)
		dst[start+1] = byte(payloadLen)
		return dst
	}
	tagSize := SizeUvarint(tag)
	lenSize := SizeUvarint(uint64(payloadLen))
	hdrSize := tagSize + lenSize
	extra := hdrSize - 2
	if extra > 0 {
		dst = slices.Grow(dst, extra)
		oldEnd := len(dst)
		dst = dst[:oldEnd+extra]
		copy(dst[start+hdrSize:], dst[start+2:oldEnd])
	}
	hdr := AppendTag(dst[start:start], field, 2)
	AppendUvarint(hdr, uint64(payloadLen))
	return dst
}
