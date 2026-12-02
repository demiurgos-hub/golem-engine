package schema

import (
	"strings"
	"testing"
)

func customVarTypes(t *testing.T) map[string]CustomTypeData {
	t.Helper()
	resolved, err := ResolveCustomTypes([]TypeSchemaFile{
		{Type: "MoveAck", Fields: map[string]TypeFieldDef{
			"input_seq": {Type: "uint32", Tag: 1}, "x": {Type: "float", Tag: 2}, "y": {Type: "float", Tag: 3},
		}},
		{Type: "Stack", Fields: map[string]TypeFieldDef{"item_id": {Type: "int32", Tag: 1}, "count": {Type: "uint32", Tag: 2}}},
		{Type: "Slot", Fields: map[string]TypeFieldDef{"stack": {Type: "Stack", Tag: 1}}},
		{Type: "Recipe", Fields: map[string]TypeFieldDef{
			"inputs": {Type: "list<Stack>", Tag: 1}, "output": {Type: "Slot", Tag: 2},
		}},
		{Type: "Blob", Fields: map[string]TypeFieldDef{"data": {Type: "bytes", Tag: 1}}},
		{Type: "Wrapped", Fields: map[string]TypeFieldDef{"blob": {Type: "Blob", Tag: 1}}},
		{Type: "Unused", Fields: map[string]TypeFieldDef{"id": {Type: "int32", Tag: 1}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]CustomTypeData{}
	for _, ct := range resolved {
		types[ct.Name] = ct
	}
	return types
}

func TestEntityVarOfOneCustomType(t *testing.T) {
	types := customVarTypes(t)
	ed := BuildEntityData(SchemaFile{Entity: "Player", Vars: map[string]SchemaVarDef{
		"ack":    {Type: "MoveAck", Tag: 1, Visibility: "owner"},
		"origin": {Type: "Stack", Tag: 2, Sync: "once"},
		"hp":     {Type: "int32", Tag: 3},
	}}, 2, types)
	if len(ed.TickVars) != 2 || len(ed.OnceVars) != 1 {
		t.Fatalf("tick %d once %d", len(ed.TickVars), len(ed.OnceVars))
	}
	ack := ed.TickVars[0]
	if !ack.IsCustom || ack.CustomType == nil || ack.CustomType.Name != "MoveAck" || !ack.OwnerOnly || ack.IsRepeated || ack.IsMap {
		t.Fatalf("ack: %+v", ack)
	}
	if ack.GoType != "MoveAck" || ack.ProtoType != "MoveAck" || ack.TSType != "MoveAck" || ack.CSType != "MoveAck" {
		t.Fatalf("ack types: %s %s %s %s", ack.GoType, ack.ProtoType, ack.TSType, ack.CSType)
	}
	if ack.TSDefault != "{ inputSeq: 0, x: 0, y: 0 }" || ack.CSDefault != "new MoveAck()" || ack.CSPresence != Reference {
		t.Fatalf("ack defaults: %q %q %q", ack.TSDefault, ack.CSDefault, ack.CSPresence)
	}
	if origin := ed.OnceVars[0]; !origin.IsCustom || origin.Sync != "once" {
		t.Fatalf("origin: %+v", origin)
	}
	if got := strings.Join(ed.CustomTypeNames, ","); got != "MoveAck,Stack" {
		t.Fatalf("CustomTypeNames = %s", got)
	}
	if len(ed.UsedCustomTypes) != 2 || ed.UsedCustomTypes[0].Name != "MoveAck" || !ed.HasCustomVars() {
		t.Fatalf("UsedCustomTypes = %+v", ed.UsedCustomTypes)
	}
	// The delta field keeps the var's wire tag and is optional.
	layout := ed.WireLayout()
	last := layout.Delta[len(layout.Delta)-1]
	if last.SnakeName != "hp" || layout.Delta[len(layout.Delta)-2].SnakeName != "ack" || !layout.Delta[len(layout.Delta)-2].Optional {
		t.Fatalf("delta layout: %+v", layout.Delta)
	}
}

func TestCustomVarTypesFollowNestedTypes(t *testing.T) {
	types := customVarTypes(t)
	player := BuildEntityData(SchemaFile{Entity: "Player", Vars: map[string]SchemaVarDef{
		"plan": {Type: "Recipe", Tag: 1}, "again": {Type: "Recipe", Tag: 2}, "list": {Type: "list<Unused>", Tag: 3},
	}}, 2, types)
	var names []string
	for _, ct := range CustomVarTypes([]EntityData{player}) {
		names = append(names, ct.Name)
	}
	// Each once; types only held in list vars are not included.
	if got := strings.Join(names, ","); got != "Recipe,Stack,Slot" {
		t.Fatalf("CustomVarTypes = %s", got)
	}
	if CustomVarTypes([]EntityData{BuildEntityData(SchemaFile{Entity: "Plain", Vars: map[string]SchemaVarDef{"hp": {Type: "int32", Tag: 1}}}, 2, types)}) != nil {
		t.Fatal("an entity without custom vars needs no equality methods")
	}
}

func TestSnapshotReuseAcceptsOnlyFlatCustomVars(t *testing.T) {
	types := customVarTypes(t)
	for typ, want := range map[string]string{
		"MoveAck": "",
		"Slot":    "", // nested, still flat
		"Recipe":  `var "v" is a Recipe`,
		"Blob":    `var "v" is a Blob`,
		"Wrapped": `var "v" is a Wrapped`,
	} {
		ed := BuildEntityData(SchemaFile{Entity: "Tile", Vars: map[string]SchemaVarDef{"v": {Type: typ, Tag: 1}}}, 2, types)
		ed.SnapshotReuse = true
		err := validateSnapshotReuse(ed)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", typ, err, want)
		}
	}
}
