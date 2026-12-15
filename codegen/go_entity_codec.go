package codegen

import (
	"fmt"
	"strings"

	"github.com/demiurgos-hub/golem-engine/schema"
)

func writeGoEntityMessage(b *strings.Builder, name string, fields []schema.EntityWireField) {
	w := func(f string, args ...any) { fmt.Fprintf(b, f+"\n", args...) }
	w("")
	w("type %s struct {", name)
	for _, f := range fields {
		typ := f.GoType
		if f.Optional && !f.IsRepeated && !f.IsMap {
			typ = "*" + typ
		}
		w("\t%s %s", f.GoName, typ)
	}
	w("}")
	w("")
	w("// Marshal encodes the message to protobuf wire format.")
	w("func (m *%s) Marshal() []byte {", name)
	w("\tvar _buf [64]byte")
	w("\t_out := m.golemAppendMarshal(_buf[:0])")
	w("\tif len(_out) == 0 { return nil }")
	w("\treturn append([]byte(nil), _out...)")
	w("}")
	w("")
	w("func (m *%s) golemAppendMarshal(dst []byte) []byte {", name)
	w("\tw := pb.NewWriter(dst)")
	for _, f := range fields {
		switch {
		case f.IsRepeated || f.IsMap:
			writeGoCollectionMarshal(b, goVarCollection(f.VarInfo), f.ProtoTag, f.Optional)
		case f.IsCustom && f.Optional:
			// A delta always carries a present value, even an all-default
			// one: the empty message then sets the var to its default.
			w("\tif m.%s != nil { w.Tag(%d, 2).Bytes(m.%s.Marshal()) }", f.GoName, f.ProtoTag, f.GoName)
		case f.IsCustom:
			w("\tif _b := m.%s.Marshal(); len(_b) > 0 { w.Tag(%d, 2).Bytes(_b) }", f.GoName, f.ProtoTag)
		default:
			writeGoFieldEncode(b, f.GoName, f.ProtoType, f.ProtoTag, f.Optional)
		}
	}
	w("\treturn w.Finish()")
	w("}")
	w("")
	w("// Unmarshal decodes the message from protobuf wire format.")
	w("func (m *%s) Unmarshal(data []byte) (retErr error) {", name)
	w("\tdefer func() { if r := recover(); r != nil { retErr = fmt.Errorf(\"pb: decode %s: %%v\", r) } }()", name)
	w("\trd := pb.NewReader(data)")
	w("\tfor !rd.Done() {")
	w("\t\tfield, wire := rd.Tag()")
	w("\t\tswitch field {")
	for _, f := range fields {
		if f.IsRepeated || f.IsMap {
			writeGoCollectionUnmarshal(b, goVarCollection(f.VarInfo), f.ProtoTag, f.Optional)
		} else if f.IsCustom {
			w("\t\tcase %d:", f.ProtoTag)
			w("\t\t\tvar _sub %s", f.GoType)
			w("\t\t\tif _err := _sub.Unmarshal(rd.Bytes()); _err != nil { return _err }")
			if f.Optional {
				w("\t\t\tm.%s = &_sub", f.GoName)
			} else {
				w("\t\t\tm.%s = _sub", f.GoName)
			}
		} else if f.Optional {
			w("\t\tcase %d:", f.ProtoTag)
			w("\t\t\tv := rd.%s()", goWriterMethod[f.ProtoType])
			w("\t\t\tm.%s = &v", f.GoName)
		} else {
			w("\t\tcase %d: m.%s = rd.%s()", f.ProtoTag, f.GoName, goWriterMethod[f.ProtoType])
		}
	}
	w("\t\tdefault: rd.Skip(wire)")
	w("\t\t}")
	w("\t}")
	w("\treturn nil")
	w("}")
}

type goCollectionField struct {
	schema.CollectionInfo
	GoName       string
	ElemIsCustom bool
}

func goVarCollection(v schema.VarInfo) goCollectionField {
	c := schema.CollectionInfo{IsRepeated: v.IsRepeated, IsMap: v.IsMap, GoType: v.GoType, ElemProtoType: v.ElemProtoType, MapKeyProtoType: v.MapKeyProtoType, ElemGoType: v.ElemGoType, MapKeyGoType: v.MapKeyGoType}
	custom := v.ElemIsCustom
	if v.Collection != nil {
		c = *v.Collection
		custom = c.CustomType != nil
	}
	return goCollectionField{c, v.GoName, custom}
}

func goCustomFieldCollection(f schema.CustomFieldInfo) goCollectionField {
	return goCollectionField{*f.Collection, f.GoName, f.ElemIsCustom}
}

func goWorldCollection(v schema.WorldFieldInfo) goCollectionField {
	return goVarCollection(schema.VarInfo{Collection: v.Collection, IsRepeated: v.IsRepeated, IsMap: v.IsMap, GoName: v.GoName, GoType: v.GoType, ElemProtoType: v.ElemProtoType, MapKeyProtoType: v.MapKeyProtoType, ElemGoType: v.ElemGoType, MapKeyGoType: v.MapKeyGoType, ElemIsCustom: v.ElemIsCustom})
}
