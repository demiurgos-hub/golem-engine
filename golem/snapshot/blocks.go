package snapshot

import (
	"fmt"
	"maps"
	"slices"
	"time"
	"unicode/utf8"
)

// Blocks holds game-owned byte strings keyed by stable world-wide names.
type Blocks map[string][]byte

const (
	MaxBlocks         = 1024
	MaxBlockNameBytes = 255
	MaxBlockBytes     = 64 << 20
)

// CheckBlock validates the addition of one block before copying its bytes.
// Used counts payload bytes already reserved across the entire capture.
func CheckBlock(name string, size, count, used int) error {
	if name == "" || len(name) > MaxBlockNameBytes || !utf8.ValidString(name) {
		return fmt.Errorf("snapshot: invalid block name")
	}
	if count >= MaxBlocks || size > MaxBlockBytes-used {
		return fmt.Errorf("snapshot: game data exceeds block count or payload limit")
	}
	return nil
}

// EncodeWithBlocks writes a v4 snapshot when game data is present and
// preserves the original record and group formats otherwise. Partitioned
// worlds require space zero and unique positive IDs even without links.
func EncodeWithBlocks(records []Record, links []AuthorityLink, blocks Blocks, fingerprint string, partitioned bool) ([]byte, error) {
	if len(blocks) == 0 {
		if partitioned || len(links) > 0 {
			return EncodePartition(records, links, fingerprint)
		}
		return EncodeRecords(records, fingerprint), nil
	}
	if partitioned || len(links) > 0 {
		if err := validatePartition(records, links); err != nil {
			return nil, err
		}
	}
	size, extra := 0, 10
	for name, b := range blocks {
		if err := CheckBlock(name, len(b), len(blocks)-1, size); err != nil {
			return nil, err
		}
		size += len(b)
		extra += len(name) + 10
	}
	w := encodePrefix(records, links, fingerprint, time.Now().UnixNano(), blockFileFormatVersion, size+extra)
	w.Uint32(uint32(len(blocks)))
	for _, name := range slices.Sorted(maps.Keys(blocks)) {
		w.String(name)
		w.Bytes(blocks[name])
	}
	return w.Finish(), nil
}

// DecodeAll validates records, explicit links and game blocks. Entity records
// can borrow data. Blocks own their bytes. Partitioned restores require Space zero.
func DecodeAll(data []byte, fingerprint string, partitioned bool) ([]Record, []AuthorityLink, Blocks, error) {
	var links []AuthorityLink
	blocks := Blocks{}
	records, err := decode(data, fingerprint, &links, &blocks)
	if err == nil && (partitioned || len(links) > 0) {
		err = validatePartition(records, links)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return records, links, blocks, nil
}

func (r *snapshotReader) readBlocks(blocks *Blocks) error {
	count := r.number()
	if r.err != nil || count == 0 || count > MaxBlocks {
		return fmt.Errorf("snapshot: invalid game block count")
	}
	used := 0
	for i := range count {
		key := r.bytes()
		payload := r.bytes()
		if r.err != nil || len(key) > MaxBlockNameBytes {
			return fmt.Errorf("snapshot: malformed game block %d", i)
		}
		name := string(key)
		if err := CheckBlock(name, len(payload), len(*blocks), used); err != nil {
			return err
		}
		if _, ok := (*blocks)[name]; ok {
			return fmt.Errorf("snapshot: duplicate block %q", name)
		}
		used += len(payload)
		(*blocks)[name] = slices.Clone(payload)
	}
	return nil
}
