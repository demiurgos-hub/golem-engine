package codegen

import "github.com/demiurgos-hub/golem-engine/schema"

func scalarWireType(name string) int     { s, _ := schema.LookupScalar(name); return s.WireType }
func scalarTSDefault(name string) string { s, _ := schema.LookupScalar(name); return s.TSDefault }
func scalarCSDefault(name string) string { s, _ := schema.LookupScalar(name); return s.CSDefault }

// msgField is a backend field view, not a schema resolution or allocation layer.
type msgField struct {
	Name, ProtoType                string
	Tag                            int
	IsOptional                     bool
	IsRepeated, IsMap              bool
	MapKeyProtoType, ElemProtoType string
	ElemIsCustom                   bool
	ElemType, MapKeyType           string
	CSPresence                     schema.CSDeltaPresence
	// IsCustom marks one value of the custom type named by ProtoType;
	// CustomDefault is its default in the target language.
	IsCustom      bool
	CustomDefault string
	// InnerFraming wraps each string or bytes list element in its own
	// length, as Go encodes and every decoder reads. Entity classes keep the
	// legacy JS/C# framing (characterized in the resolution tests).
	InnerFraming bool
}

func (f msgField) csPresence() schema.CSDeltaPresence {
	return (schema.VarInfo{CSPresence: f.CSPresence, ProtoType: f.ProtoType, IsRepeated: f.IsRepeated, IsMap: f.IsMap}).DeltaPresenceCS()
}

// useCollection projects resolved schema metadata into one backend's field view.
func (f *msgField) useCollection(c *schema.CollectionInfo, elementType, keyType string) {
	f.IsRepeated, f.IsMap = c.IsRepeated, c.IsMap
	f.ElemProtoType, f.MapKeyProtoType = c.ElemProtoType, c.MapKeyProtoType
	f.ElemIsCustom = c.CustomType != nil
	f.ElemType, f.MapKeyType = elementType, keyType
}

type payloadSpec struct {
	Name     string
	EntityID bool
	Fields   []schema.PayloadFieldInfo
	Decode   bool
}

func commandPayload(cmd schema.CommandData) payloadSpec {
	p := payloadSpec{Name: cmd.Name + "Command", EntityID: cmd.Target == "entity"}
	for _, field := range cmd.Fields {
		p.Fields = append(p.Fields, schema.PayloadFieldInfo(field))
	}
	return p
}

func eventPayload(event schema.EventData) payloadSpec {
	p := payloadSpec{Name: event.Name + "Event", EntityID: event.EntityType != "", Decode: true}
	for _, field := range event.Fields {
		p.Fields = append(p.Fields, schema.PayloadFieldInfo(field))
	}
	return p
}

// goOwnedCopy returns the Go expression for an owned copy of src, the value
// of var v, as opted-in snapshot_reuse entities hand it across their public
// boundaries: bytes cloned, lists and dicts copied element by element with
// custom elements and bytes cloned, custom values through golemClone. The
// clone helpers live in the generated codec (writeGoCloneHelpers). The
// expression runs in the constructor too, whose parameters are named after
// the vars, so it uses no predeclared identifier (no nil) and only helpers
// whose names start with an underscore, which no var or protocol message name
// can produce.
func goOwnedCopy(v schema.VarInfo, src string) string {
	switch {
	case v.IsBytes():
		return "_bytes.Clone(" + src + ")"
	case v.IsCustom:
		return src + ".golemClone()"
	case v.IsRepeated || v.IsMap:
		kind := "List"
		if v.IsMap {
			kind = "Map"
		}
		return goCollectionCopy(kind, src, v.ElemIsCustom, v.ElemProtoType)
	default:
		return src
	}
}

// goElemCopy returns an owned copy of src, one element of list or dict var v.
func goElemCopy(v schema.VarInfo, src string) string {
	switch {
	case v.ElemIsCustom:
		return src + ".golemClone()"
	case v.ElemProtoType == "bytes":
		return "_golemCloneBytes(&" + src + ")"
	default:
		return src
	}
}

// goCollectionCopy returns an owned copy of src, a list (kind "List") or
// dict ("Map"): custom elements cloned through their golemClone method
// (the element type is inferred, so the expression names no type a parameter
// could shadow), bytes elements cloned, other elements copied.
func goCollectionCopy(kind, src string, elemCustom bool, elemProtoType string) string {
	switch {
	case elemCustom:
		return "_golemCloneCustom" + kind + "(" + src + ")"
	case elemProtoType == "bytes":
		return "_golemClone" + kind + "(" + src + ", _golemCloneBytes)"
	default:
		return "_golemCopy" + kind + "(" + src + ")"
	}
}

type goFullStateView struct {
	Name   string
	Is3D   bool
	Fields []schema.VarInfo
}

func goFullStateProjection(entity schema.EntityData, includeOwner bool) goFullStateView {
	v := goFullStateView{Name: entity.Name, Is3D: entity.Is3D}
	for _, field := range entity.AllVars {
		if includeOwner || !field.OwnerOnly {
			v.Fields = append(v.Fields, field)
		}
	}
	return v
}
