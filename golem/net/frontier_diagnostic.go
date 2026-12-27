package net

import "sync/atomic"

var frontierNew, frontierDuplicate atomic.Uint64

// FrontierInputs returns cumulative accepted and duplicate reliable-unordered
// messages in the isolated benchmark server.
func FrontierInputs() (uint64, uint64) { return frontierNew.Load(), frontierDuplicate.Load() }
