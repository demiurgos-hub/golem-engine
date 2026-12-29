package snapshot

import (
	"fmt"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
)

// AuthorityLink binds an explicit group member to its lead by persistent ID.
type AuthorityLink struct {
	Lead, Member int64
}

// Freeze captures persistent records on the simulation owner. The result owns
// its state bytes, even when FullUpdate or the optional cache reuses storage.
// The same concurrency requirements as Capture apply.
func Freeze(entities []registry.IncarnatedEntity, cache *RecordCache) ([]Record, error) {
	if cache != nil {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		defer func() { clear(cache.slots); clear(cache.meta) }()
	}
	records, err := captureIncarnated(entities, cache)
	if err != nil {
		return nil, err
	}
	if cache != nil {
		records = append([]Record(nil), records...)
	}
	size := 0
	for _, rec := range records {
		size += len(rec.StateData)
	}
	buf := make([]byte, size)
	for i := range records {
		n := copy(buf, records[i].StateData)
		records[i].StateData = buf[:n:n]
		buf = buf[n:]
	}
	return records, nil
}

// EncodeRecords encodes frozen entity records with their original spaces.
func EncodeRecords(records []Record, fingerprint string) []byte {
	return encode(records, fingerprint, time.Now().UnixNano())
}

// EncodePartition combines frozen space-zero records and explicit links into
// one snapshot. Without links the result remains compatible with version 1.
func EncodePartition(records []Record, links []AuthorityLink, fingerprint string) ([]byte, error) {
	if err := validatePartition(records, links); err != nil {
		return nil, err
	}
	version := fileFormatVersion
	if len(links) > 0 {
		version = groupedFileFormatVersion
	}
	return encodeFile(records, links, fingerprint, time.Now().UnixNano(), version), nil
}

// DecodePartition validates space-zero snapshots of all supported versions.
// Keep data unchanged until restoration completes. Decode and Load reject
// version 3 so callers cannot silently discard authority links.
func DecodePartition(data []byte, fingerprint string) ([]Record, []AuthorityLink, error) {
	var links []AuthorityLink
	records, err := decode(data, fingerprint, &links)
	if err == nil {
		err = validatePartition(records, links)
	}
	if err != nil {
		return nil, nil, err
	}
	return records, links, nil
}

func validatePartition(records []Record, links []AuthorityLink) error {
	if uint64(len(records)) > uint64(^uint32(0)) {
		return fmt.Errorf("snapshot: too many partition records")
	}
	// A lead may occur on several links, but cannot itself be a follower.
	const (
		free   = 1
		lead   = 2
		member = 3
	)
	roles := make(map[int64]uint8, len(records))
	for _, r := range records {
		if r.Space != 0 {
			return fmt.Errorf("snapshot: entity %d in space %d requires space zero for partitioned restoration", r.EntityID, r.Space)
		}
		if r.EntityID <= 0 || r.TypeName == "" || roles[r.EntityID] != 0 {
			return fmt.Errorf("snapshot: invalid or duplicate entity %d (%s)", r.EntityID, r.TypeName)
		}
		roles[r.EntityID] = free
	}
	for _, l := range links {
		if l.Lead == l.Member || roles[l.Lead] == 0 || roles[l.Lead] == member || roles[l.Member] != free {
			return fmt.Errorf("snapshot: invalid authority link from %d to %d", l.Lead, l.Member)
		}
		roles[l.Lead], roles[l.Member] = lead, member
	}
	return nil
}
