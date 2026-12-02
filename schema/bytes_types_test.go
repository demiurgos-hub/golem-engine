package schema

import (
	"strings"
	"testing"
)

// Bytes are supported as entity vars, list and dict values, custom type
// fields, command, event and world fields; IsBytes marks only single values.
func TestBytesVarInfo(t *testing.T) {
	ed := BuildEntityData(SchemaFile{Entity: "Chunk", Vars: map[string]SchemaVarDef{
		"ground": {Type: "bytes", Tag: 1}, "layers": {Type: "list<bytes>", Tag: 2},
		"named": {Type: "dict<string, bytes>", Tag: 3}, "hp": {Type: "int32", Tag: 4},
	}}, 2, nil)
	got := map[string]bool{}
	for _, v := range ed.AllVars {
		got[v.SnakeName] = v.IsBytes()
	}
	if !got["ground"] || got["layers"] || got["named"] || got["hp"] {
		t.Fatalf("IsBytes = %v", got)
	}
	if !ed.HasBytesVars() {
		t.Fatal("HasBytesVars = false")
	}
	if BuildEntityData(SchemaFile{Entity: "Plain", Vars: map[string]SchemaVarDef{"layers": {Type: "list<bytes>", Tag: 1}}}, 2, nil).HasBytesVars() {
		t.Fatal("HasBytesVars counts list<bytes>")
	}
}

func TestBytesMapKeyRejected(t *testing.T) {
	_, err := resolveCollection("dict<bytes, int32>", nil, scalarFirst)
	if err == nil || !strings.Contains(err.Error(), `map key type "bytes"`) {
		t.Fatalf("dict<bytes, int32>: %v", err)
	}
}

func TestCatalogWithBytesFieldRejected(t *testing.T) {
	types := map[string]CustomTypeData{"Tile": BuildCustomTypeData(TypeSchemaFile{Type: "Tile", Fields: map[string]TypeFieldDef{
		"id": {Type: "int32", Tag: 1}, "pixels": {Type: "bytes", Tag: 2},
	}})}
	for _, key := range []string{"", "id", "pixels"} {
		_, err := ResolveCatalog("Tiles", &WorldSourceDef{Format: "catalog", File: "tiles.yaml", Type: "Tile", Key: key}, types)
		if err == nil || !strings.Contains(err.Error(), `bytes field "pixels"`) {
			t.Fatalf("key %q: %v", key, err)
		}
	}
}

func TestBytesExtractRejected(t *testing.T) {
	src := &WorldSourceDef{Format: "tiled", File: "map.json", Extract: []WorldExtractDef{{Name: "speed", Type: "float"}, {Name: "blob", Type: "bytes"}}}
	if err := validateWorldSource("map.yaml", src); err == nil || !strings.Contains(err.Error(), `"blob"`) {
		t.Fatalf("bytes extract: %v", err)
	}
	src.Extract = src.Extract[:1]
	if err := validateWorldSource("map.yaml", src); err != nil {
		t.Fatalf("float extract: %v", err)
	}
}
