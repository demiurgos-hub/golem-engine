package schema

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateSnapshotReuse(t *testing.T) {
	no := false
	for _, tc := range []struct {
		name string
		sf   SchemaFile
		want string
	}{
		{"scalars and bytes", SchemaFile{Entity: "Tile", SnapshotReuse: true, Vars: map[string]SchemaVarDef{"hp": {Type: "int32", Tag: 1}, "ground": {Type: "bytes", Tag: 2}}}, ""},
		{"list", SchemaFile{Entity: "Tile", SnapshotReuse: true, Vars: map[string]SchemaVarDef{"layers": {Type: "list<int32>", Tag: 1}}}, `var "layers" is a list or dict`},
		{"dict", SchemaFile{Entity: "Tile", SnapshotReuse: true, Vars: map[string]SchemaVarDef{"named": {Type: "dict<string, int32>", Tag: 1}}}, `var "named" is a list or dict`},
		{"transient", SchemaFile{Entity: "Tile", SnapshotReuse: true, Persistent: &no}, "needs a persistent entity type"},
		{"off", SchemaFile{Entity: "Tile", Vars: map[string]SchemaVarDef{"layers": {Type: "list<int32>", Tag: 1}}}, ""},
	} {
		// Build without the flag (BuildEntityData exits on an invalid one),
		// then validate with it.
		sf := tc.sf
		vars := sf.Vars
		sf.Vars, sf.SnapshotReuse = nil, false
		ed := BuildEntityData(sf, 2, nil)
		ed.SnapshotReuse = tc.sf.SnapshotReuse
		for _, k := range SortedKeys(vars) {
			tmp := BuildEntityData(SchemaFile{Entity: "Tmp", Vars: map[string]SchemaVarDef{k: vars[k]}}, 2, nil)
			ed.AllVars = append(ed.AllVars, tmp.AllVars...)
		}
		err := validateSnapshotReuse(ed)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestLoadSchemasReadsSnapshotReuse(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tile.yaml"), []byte("entity: Tile\nsnapshot_reuse: true\nvars:\n  ground: { type: bytes, tag: 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entities, err := LoadSchemas(dir, 2, nil)
	if err != nil || len(entities) != 1 || !entities[0].SnapshotReuse {
		t.Fatalf("entities: %+v %v", entities, err)
	}
}
