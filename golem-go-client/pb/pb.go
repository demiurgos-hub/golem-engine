// Package pb re-exports the lightweight protobuf helpers used by generated Go clients.
package pb

import serverpb "github.com/demiurgos-hub/golem-engine/golem/pb"

// Reader is a minimal protobuf wire-format decoder.
type Reader = serverpb.Reader

// Writer is a minimal protobuf wire-format encoder.
type Writer = serverpb.Writer

// NewReader creates a Reader over buf.
func NewReader(buf []byte) *Reader { return serverpb.NewReader(buf) }

// NewWriter creates a Writer that appends encoded bytes to buf.
func NewWriter(buf []byte) Writer { return serverpb.NewWriter(buf) }

// SizeUvarint returns the number of bytes required to encode v as a varint.
func SizeUvarint(v uint64) int { return serverpb.SizeUvarint(v) }

// AppendUvarint appends v encoded as an unsigned protobuf varint to dst.
func AppendUvarint(dst []byte, v uint64) []byte { return serverpb.AppendUvarint(dst, v) }

// AppendTag appends a protobuf field tag to dst.
func AppendTag(dst []byte, field, wireType int) []byte { return serverpb.AppendTag(dst, field, wireType) }

// AppendInt32 appends a signed 32-bit integer encoded as a varint to dst.
func AppendInt32(dst []byte, v int32) []byte { return serverpb.AppendInt32(dst, v) }

// AppendInt64 appends a signed 64-bit integer encoded as a varint to dst.
func AppendInt64(dst []byte, v int64) []byte { return serverpb.AppendInt64(dst, v) }

// AppendUint32 appends an unsigned 32-bit integer encoded as a varint to dst.
func AppendUint32(dst []byte, v uint32) []byte { return serverpb.AppendUint32(dst, v) }

// AppendUint64 appends an unsigned 64-bit integer encoded as a varint to dst.
func AppendUint64(dst []byte, v uint64) []byte { return serverpb.AppendUint64(dst, v) }

// AppendSint32 appends a zigzag-encoded signed 32-bit integer to dst.
func AppendSint32(dst []byte, v int32) []byte { return serverpb.AppendSint32(dst, v) }

// AppendSint64 appends a zigzag-encoded signed 64-bit integer to dst.
func AppendSint64(dst []byte, v int64) []byte { return serverpb.AppendSint64(dst, v) }

// AppendBool appends a boolean encoded as a single-byte varint to dst.
func AppendBool(dst []byte, v bool) []byte { return serverpb.AppendBool(dst, v) }

// AppendFloat32 appends a 32-bit float in little-endian fixed format to dst.
func AppendFloat32(dst []byte, v float32) []byte { return serverpb.AppendFloat32(dst, v) }

// AppendFloat64 appends a 64-bit float in little-endian fixed format to dst.
func AppendFloat64(dst []byte, v float64) []byte { return serverpb.AppendFloat64(dst, v) }

// AppendString appends a length-delimited UTF-8 string to dst.
func AppendString(dst []byte, v string) []byte { return serverpb.AppendString(dst, v) }

// AppendBytes appends a length-delimited byte slice to dst.
func AppendBytes(dst []byte, v []byte) []byte { return serverpb.AppendBytes(dst, v) }

// AppendFramedMessage appends a length-delimited protobuf field to dst.
func AppendFramedMessage(dst []byte, field int, payload []byte) []byte {
	return serverpb.AppendFramedMessage(dst, field, payload)
}

// PatchFramedHeader patches a 2-byte reserved header at dst[start:] written
// before appending a length-delimited payload into dst[start+2:].
func PatchFramedHeader(dst []byte, start int, field int) []byte {
	return serverpb.PatchFramedHeader(dst, start, field)
}

// Float32 returns a pointer to v.
func Float32(v float32) *float32 { return serverpb.Float32(v) }

// Float64 returns a pointer to v.
func Float64(v float64) *float64 { return serverpb.Float64(v) }

// Int32 returns a pointer to v.
func Int32(v int32) *int32 { return serverpb.Int32(v) }

// Int64 returns a pointer to v.
func Int64(v int64) *int64 { return serverpb.Int64(v) }

// Uint32 returns a pointer to v.
func Uint32(v uint32) *uint32 { return serverpb.Uint32(v) }

// Uint64 returns a pointer to v.
func Uint64(v uint64) *uint64 { return serverpb.Uint64(v) }

// Bool returns a pointer to v.
func Bool(v bool) *bool { return serverpb.Bool(v) }

// String returns a pointer to v.
func String(v string) *string { return serverpb.String(v) }

// Float32BitsEqual reports whether a and b have the same bits, which is
// whether they encode alike on the wire.
func Float32BitsEqual(a, b float32) bool { return serverpb.Float32BitsEqual(a, b) }

// Float64BitsEqual is Float32BitsEqual for float64.
func Float64BitsEqual(a, b float64) bool { return serverpb.Float64BitsEqual(a, b) }
