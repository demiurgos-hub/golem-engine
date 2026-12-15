package codegen

import (
	"fmt"
	"strings"

	"github.com/demiurgos-hub/golem-engine/schema"
)

// Scalar deltas can be encoded directly from the locked entity without
// building an optional-pointer message tree. Use the same ordered layout and
// scalar methods as the general codec, including presence for zero values.
func goStreamEncoder(e schema.EntityData) string {
	if e.UpdateTag == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("func (s *Synced" + e.Name + ") golem_appendDelta(dst []byte) ([]byte,bool) {\n")
	b.WriteString("s.mu.Lock()\nmask:=s.dirty\ns.lastFlushMask=mask\ns.golem_repoll=mask!=0\ns.dirty=0\nif mask==0{s.mu.Unlock();return dst,false}\n")
	fmt.Fprintf(&b, "var w pb.Writer\nw.Reset(dst)\nstart:=w.BeginMessage(%d)\n", e.UpdateTag+1)
	for _, f := range e.WireLayout().Delta {
		method := goWriterMethod[f.ProtoType]
		if method == "" || f.IsRepeated || f.IsMap || f.IsCustom {
			return ""
		}
		name := f.FieldName
		if f.Role == "identity" {
			name = "entityID"
		}
		if f.Optional {
			fmt.Fprintf(&b, "if mask&%sField%s!=0 {", e.LowerName, f.GoName)
		} else {
			fmt.Fprintf(&b, "if s.%s!=0 {", name)
		}
		fmt.Fprintf(&b, "w.Tag(%d,%d).%s(s.%s)}\n", f.ProtoTag, scalarWireType(f.ProtoType), method, name)
	}
	b.WriteString("s.mu.Unlock()\nw.EndMessage(start)\n")
	public := "true"
	if e.HasOwnerVars() {
		public = "mask&" + e.LowerName + "OwnerOnlyMask==0"
	}
	fmt.Fprintf(&b, "return w.Finish(),%s\n}\n", public)
	return b.String()
}
