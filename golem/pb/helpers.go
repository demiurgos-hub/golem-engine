package pb

import "math"

// Pointer helpers for optional protobuf fields (used by generated Delta structs).

// Float32 returns a pointer to v.
func Float32(v float32) *float32 { return &v }

// Float64 returns a pointer to v.
func Float64(v float64) *float64 { return &v }

// Int32 returns a pointer to v.
func Int32(v int32) *int32 { return &v }

// Int64 returns a pointer to v.
func Int64(v int64) *int64 { return &v }

// Uint32 returns a pointer to v.
func Uint32(v uint32) *uint32 { return &v }

// Uint64 returns a pointer to v.
func Uint64(v uint64) *uint64 { return &v }

// Bool returns a pointer to v.
func Bool(v bool) *bool { return &v }

// String returns a pointer to v.
func String(v string) *string { return &v }

// Float32BitsEqual reports whether a and b have the same bits, which is
// whether they encode alike on the wire: +0 and -0 differ, and a NaN equals
// a NaN with the same bits. Generated code uses it to tell whether a float
// in a list changed.
func Float32BitsEqual(a, b float32) bool { return math.Float32bits(a) == math.Float32bits(b) }

// Float64BitsEqual is Float32BitsEqual for float64.
func Float64BitsEqual(a, b float64) bool { return math.Float64bits(a) == math.Float64bits(b) }
