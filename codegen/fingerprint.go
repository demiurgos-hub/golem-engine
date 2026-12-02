package codegen

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"

	"github.com/demiurgos-hub/golem-engine/schema"
)

// ComputeSchemaFingerprint returns a lowercase hex SHA-256 that covers only
// the parts of the entity schemas that can cause silent data corruption when
// loading a snapshot: entity type names (used by RestoreEntity dispatch) and
// the implicit position encoding and the (tag → protoType) mapping for each
// variable.
//
// Notably excluded: variable names, sync modes, and the persistent flag.
// This means renaming a variable, adding or removing variables, or changing
// sync/persistent settings does NOT change the fingerprint and does NOT
// invalidate existing snapshots. Only reassigning a tag number or changing
// a variable's type at an existing tag will produce a new fingerprint.
//
// A var that holds a custom type, alone or as the element of a list or dict,
// records the type's wire layout instead of its name: the tag and type of
// every field, nested types and lists expanded, so changing a field's type
// inside it changes the fingerprint too. Other vars keep their line as it
// always was, so fingerprints of schemas without such vars do not change.
// Lists and dicts of scalars still record only their tag (see
// fingerprintVarType).
func ComputeSchemaFingerprint(entities []schema.EntityData) string {
	// Sort entities by name for a deterministic canonical string.
	sorted := make([]schema.EntityData, len(entities))
	copy(sorted, entities)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	var b strings.Builder
	b.WriteString("implicit-position:float32\n")
	for _, e := range sorted {
		b.WriteString(e.Name)
		b.WriteByte('\n')

		// AllVars are already in user-tag order (set by BuildEntityData).
		// Only tag and protoType are included — variable names and sync mode
		// do not affect how snapshot bytes are encoded or decoded.
		for _, v := range e.AllVars {
			fmt.Fprintf(&b, "%d:%s\n", v.UserTag, fingerprintVarType(v))
		}
	}

	sum := sha256.Sum256([]byte(b.String()))
	return fmt.Sprintf("%x", sum)
}

// fingerprintVarType is the type a var records in the fingerprint: its proto
// type, or for a var that holds a custom type the type's layout, wrapped in
// list<...> or dict<key,...> for a collection. Collections of scalars keep
// the empty proto type they always recorded, which leaves their element type
// out of the fingerprint; including it would change the fingerprint of every
// schema with such a var.
func fingerprintVarType(v schema.VarInfo) string {
	switch {
	case v.IsCustom && v.CustomType != nil:
		return customTypeLayout(*v.CustomType)
	case v.Collection != nil && v.Collection.CustomType != nil:
		layout := customTypeLayout(*v.Collection.CustomType)
		if v.IsMap {
			return "dict<" + v.MapKeyProtoType + "," + layout + ">"
		}
		return "list<" + layout + ">"
	default:
		return v.ProtoType
	}
}

// customTypeLayout writes a custom type's fields in tag order as
// {tag:type,...}, with nested types expanded; type names are left out,
// since renaming a type does not change its encoding.
func customTypeLayout(ct schema.CustomTypeData) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, f := range ct.Fields {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d:", f.ProtoTag)
		switch {
		case f.IsRepeated && f.Collection != nil && f.Collection.CustomType != nil:
			b.WriteString("list<" + customTypeLayout(*f.Collection.CustomType) + ">")
		case f.IsRepeated:
			b.WriteString("list<" + f.ElemProtoType + ">")
		case f.IsCustom && f.Custom != nil:
			b.WriteString(customTypeLayout(*f.Custom))
		default:
			b.WriteString(f.ProtoType)
		}
	}
	b.WriteByte('}')
	return b.String()
}
