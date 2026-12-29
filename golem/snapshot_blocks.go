package golem

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

// PutBlock copies a named game value during the local capture hook. Names
// must be unique across the world. Any invalid addition fails the whole save.
func (h *SnapshotCapture) PutBlock(name string, data []byte) error {
	c := h.generation
	if c == nil {
		return errors.New("snapshot: PutBlock outside capture")
	}
	if h.err != nil {
		return h.err
	}
	c.blockMu.Lock()
	if _, exists := c.blocks[name]; exists {
		h.err = fmt.Errorf("snapshot: duplicate block %q", name)
	} else {
		h.err = snapshot.CheckBlock(name, len(data), len(c.blocks), c.blockBytes)
	}
	if h.err != nil {
		c.blockMu.Unlock()
		return h.err
	}
	if c.blocks == nil {
		c.blocks = make(snapshot.Blocks)
	}
	c.blocks[name] = nil
	c.blockBytes += len(data)
	c.blockMu.Unlock()
	// Reserve name and size together, but copy without holding up other Workers.
	owned := slices.Clone(data)
	c.blockMu.Lock()
	c.blocks[name] = owned
	c.blockMu.Unlock()
	return nil
}

// OnSnapshotRestore installs a startup validator on the ordinary or parent
// Server. Stage without changing live state. The returned commit, if any,
// must not fail and runs only after successful restoration, before AfterRestore.
// Legacy files supply an empty collection.
func (s *Server) OnSnapshotRestore(fn func(snapshot.Blocks) (func(), error)) {
	if s.Partitioned() && s.worker != nil {
		panic(ErrPartitioned)
	}
	s.snapshotRestore = fn
}

func (s *Server) decodeSnapshot(data []byte, fp string) ([]snapshot.Record, []snapshot.AuthorityLink, func(), error) {
	records, links, blocks, err := snapshot.DecodeAll(data, fp, s.Partitioned())
	if err != nil {
		return nil, nil, nil, err
	}
	if !s.Partitioned() && len(links) > 0 {
		return nil, nil, nil, errors.New("snapshot: authority groups require partitioned restoration")
	}
	var commit func()
	if s.snapshotRestore != nil {
		commit, err = s.snapshotRestore(blocks)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("snapshot: game data: %w", err)
		}
	} else if len(blocks) > 0 {
		return nil, nil, nil, errors.New("snapshot: game data requires OnSnapshotRestore")
	}
	if commit == nil {
		commit = func() {}
	}
	return records, links, commit, nil
}

func (s *Server) readSnapshot(path, fp string) ([]snapshot.Record, func(), error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot: reading file: %w", err)
	}
	records, _, commit, err := s.decodeSnapshot(data, fp)
	return records, commit, err
}
