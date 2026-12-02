package codegen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// prepareJSBakeProject returns a temporary project directory whose
// node_modules holds the built golem-js runtime and the TypeScript compiler,
// so a js-client bake compiles its output. It skips when they are missing.
func prepareJSBakeProject(t *testing.T) string {
	t.Helper()
	engine, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	typescript := filepath.Join(engine, "golem-js", "node_modules", "typescript")
	runtime := filepath.Join(engine, "golem-js", "dist", "index.d.ts")
	for _, file := range []string{filepath.Join(typescript, "lib", "tsc.js"), runtime} {
		if _, err := os.Stat(file); err != nil {
			if os.Getenv("GOLEM_REQUIRE_CONSUMERS") == "1" {
				t.Fatal(err)
			}
			t.Skip("build golem-js and install its dependencies first")
		}
	}
	if _, err := exec.LookPath("node"); err != nil {
		if os.Getenv("GOLEM_REQUIRE_CONSUMERS") == "1" {
			t.Fatal(err)
		}
		t.Skip("Node.js required")
	}
	dir := t.TempDir()
	copyTree(t, filepath.Join(engine, "golem-js", "dist"), filepath.Join(dir, "node_modules", "golem-engine", "dist"), nil)
	copyTree(t, filepath.Join(engine, "golem-js", "package.json"), filepath.Join(dir, "node_modules", "golem-engine", "package.json"), nil)
	copyTree(t, filepath.Join(typescript, "package.json"), filepath.Join(dir, "node_modules", "typescript", "package.json"), nil)
	copyTree(t, filepath.Join(typescript, "lib"), filepath.Join(dir, "node_modules", "typescript", "lib"), func(name string) bool {
		return name == "tsc.js" || name == "_tsc.js" || strings.HasPrefix(name, "lib.") && strings.HasSuffix(name, ".d.ts")
	})
	return dir
}

// writeGoConsumerModule writes a go.mod that builds dir against this engine's
// source.
func writeGoConsumerModule(t *testing.T, dir, module string) {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.ToSlash(root)
	writeConsumerFile(t, dir, "go.mod", fmt.Sprintf(`module %s
go 1.25.4
require github.com/demiurgos-hub/golem-engine v0.0.0
replace github.com/demiurgos-hub/golem-engine => %s
replace github.com/demiurgos-hub/golem-engine/golem/collision => %s/golem/collision
replace github.com/demiurgos-hub/golem-engine/golem/nav => %s/golem/nav
replace github.com/demiurgos-hub/golem-engine/golem/physics3d => %s/golem/physics3d
`, module, root, root, root, root))
}

// TestBakeFullProjectCompiles runs the whole bake, as the golem-bake CLI does,
// for a project that uses custom types in commands, events, entity lists and
// catalogs, nested custom types, lists in custom types and bytes vars, then
// compiles every generated TypeScript file (Bake runs tsc for js-client) and
// builds and vets the generated Go.
func TestBakeFullProjectCompiles(t *testing.T) {
	dir := prepareJSBakeProject(t)
	writeConsumerFile(t, dir, "golem.yaml", `entity_schema: schemas/entities
types_schema: schemas/types
command_schema: schemas/commands
event_schema: schemas/events
world_schema: schemas/world
simulation:
  dimensions: 2
proto:
  package: fullbake
  out: generated/entities.proto
integrations:
  go-server:
    out: generated
    package: generated
  js-client:
    out: web/generated
`)
	writeConsumerFile(t, dir, "schemas/types/stack.yaml", "type: Stack\nfields:\n  item_id: { type: int32, tag: 1 }\n  count: { type: uint32, tag: 2 }\n")
	writeConsumerFile(t, dir, "schemas/types/patch.yaml", "type: Patch\nfields:\n  id: { type: int32, tag: 1 }\n  data: { type: bytes, tag: 2 }\n")
	writeConsumerFile(t, dir, "schemas/types/recipe.yaml", "type: Recipe\nfields:\n  id: { type: int32, tag: 1 }\n  inputs: { type: list<Stack>, tag: 2 }\n  output: { type: Stack, tag: 3 }\n  tags: { type: list<string>, tag: 4 }\n")
	writeConsumerFile(t, dir, "schemas/entities/tile.yaml", "entity: Tile\nsnapshot_reuse: true\nvars:\n  ground: { type: bytes, tag: 1, visibility: owner }\n  height: { type: float, tag: 2 }\n  anchor: { type: Stack, tag: 3 }\n  nodes: { type: list<Stack>, tag: 4 }\n  recipes: { type: \"dict<int32, Recipe>\", tag: 5 }\n")
	writeConsumerFile(t, dir, "schemas/entities/crafter.yaml", "entity: Crafter\nvars:\n  known: { type: list<Recipe>, tag: 1 }\n  current: { type: Recipe, tag: 2, visibility: owner }\n  origin: { type: Stack, tag: 3, sync: once }\n")
	writeConsumerFile(t, dir, "schemas/commands/craft.yaml", "command: Craft\ntarget: entity\nentity_type: Crafter\nfields:\n  patch: Patch\n  cost: Stack\n")
	writeConsumerFile(t, dir, "schemas/events/crafted.yaml", "event: Crafted\ntarget: global\nfields:\n  recipe: Recipe\n")
	writeConsumerFile(t, dir, "schemas/world/recipes.yaml", "world: Recipes\nsource:\n  format: catalog\n  file: data/recipes.yaml\n  type: Recipe\n  key: id\n")
	// A catalog type named like a scalar converter must not collide with it.
	writeConsumerFile(t, dir, "schemas/types/string.yaml", "type: String\nfields:\n  id: { type: int32, tag: 1 }\n  value: { type: string, tag: 2 }\n")
	writeConsumerFile(t, dir, "schemas/world/strings.yaml", "world: Strings\nsource:\n  format: catalog\n  file: data/strings.yaml\n  type: String\n  key: id\n")
	writeConsumerFile(t, dir, "data/strings.yaml", "- id: 1\n  value: one\n")
	writeConsumerFile(t, dir, "data/recipes.yaml", "- id: 1\n  inputs: [{item_id: 2, count: 3}]\n  output: {item_id: 4, count: 1}\n")
	if err := Bake(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "web/generated/client.d.ts")); err != nil {
		t.Fatal("js-client output did not compile:", err)
	}
	writeGoConsumerModule(t, dir, "fullbake")
	runConsumer(t, dir, "go", "mod", "tidy")
	runConsumer(t, dir, "go", "vet", "./...")
}

// TestBakeChecksCatalogKeysLikeTheLoader fails the bake for keys the loader
// would read as equal (1 and '1' for an int32 key) or could not read at all.
func TestBakeChecksCatalogKeysLikeTheLoader(t *testing.T) {
	for data, want := range map[string]string{
		"- id: 1\n- id: '1'\n":     "duplicate key 1",
		"- id: {invalid: value}\n": "got a mapping",
	} {
		dir := t.TempDir()
		writeConsumerFile(t, dir, "golem.yaml", "entity_schema: schemas/entities\ntypes_schema: schemas/types\nworld_schema: schemas/world\nproto:\n  package: keys\n  out: generated/entities.proto\nintegrations:\n  go-server:\n    out: generated\n    package: generated\n")
		writeConsumerFile(t, dir, "schemas/entities/marker.yaml", "entity: Marker\nvars:\n  hp: { type: int32, tag: 1 }\n")
		writeConsumerFile(t, dir, "schemas/types/item.yaml", "type: Item\nfields:\n  id: { type: int32, tag: 1 }\n")
		writeConsumerFile(t, dir, "schemas/world/items.yaml", "world: Items\nsource:\n  format: catalog\n  file: data/items.yaml\n  type: Item\n  key: id\n")
		writeConsumerFile(t, dir, "data/items.yaml", data)
		if err := Bake(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", data, err, want)
		}
	}
}

// TestBakeVarNamesNeverShadowGeneratedCode bakes entities, plain and opted
// into snapshot_reuse, whose vars are named like what the generated
// constructor body could refer to: predeclared identifiers (len, nil, int64),
// the clone helpers' former names and a lowercase custom type. The
// constructor's parameters are named after the vars, so the body must refer
// only to names no var can produce. The generated Go must build and vet.
func TestBakeVarNamesNeverShadowGeneratedCode(t *testing.T) {
	dir := t.TempDir()
	writeConsumerFile(t, dir, "golem.yaml", "entity_schema: schemas/entities\ntypes_schema: schemas/types\nproto:\n  package: shadow\n  out: generated/entities.proto\nintegrations:\n  go-server:\n    out: generated\n    package: generated\n  go-client:\n    out: client\n    package: client\n")
	writeConsumerFile(t, dir, "schemas/types/cell.yaml", "type: Cell\nfields:\n  id: { type: int32, tag: 1 }\n  data: { type: bytes, tag: 2 }\n  weights: { type: list<float>, tag: 3 }\n")
	writeConsumerFile(t, dir, "schemas/types/item.yaml", "type: item\nfields:\n  id: { type: int32, tag: 1 }\n  tags: { type: list<string>, tag: 2 }\n  cells: { type: list<Cell>, tag: 3 }\n")
	vars := "vars:\n" +
		"  len: { type: int32, tag: 1 }\n  nil: { type: int32, tag: 2 }\n  int64: { type: int32, tag: 3 }\n" +
		"  golem_clone_list: { type: int32, tag: 4 }\n  golem_clone_map: { type: int32, tag: 5 }\n  golem_clone_bytes: { type: int32, tag: 6 }\n" +
		"  item: { type: int32, tag: 7 }\n  cell: { type: int32, tag: 8 }\n" +
		"  cells: { type: list<Cell>, tag: 9 }\n  cell_map: { type: \"dict<int32, Cell>\", tag: 10 }\n" +
		"  blobs: { type: list<bytes>, tag: 11 }\n  blob_map: { type: \"dict<string, bytes>\", tag: 12 }\n" +
		"  ints: { type: list<int32>, tag: 13 }\n  int_map: { type: \"dict<int32, int64>\", tag: 14 }\n" +
		"  items: { type: list<item>, tag: 15 }\n  item_map: { type: \"dict<string, item>\", tag: 16 }\n" +
		"  one: { type: item, tag: 17 }\n  raw: { type: bytes, tag: 18 }\n"
	writeConsumerFile(t, dir, "schemas/entities/plain.yaml", "entity: Plain\npersistent: true\n"+vars)
	writeConsumerFile(t, dir, "schemas/entities/reused.yaml", "entity: Reused\npersistent: true\nsnapshot_reuse: true\n"+vars)
	if err := Bake(dir); err != nil {
		t.Fatal(err)
	}
	writeGoConsumerModule(t, dir, "shadow")
	runConsumer(t, dir, "go", "mod", "tidy")
	runConsumer(t, dir, "go", "vet", "./...")
}

// TestBakePayloadFieldsNeverShadowGeneratedCode bakes events of every target
// and commands whose fields are named like the locals of the generated
// senders (b, evt, se, data, sid, err): the generated Go must build and vet.
// It also compiles the C# codec of a type holding a scalar named like a
// custom type (cell beside list<Cell>), whose property would hide the type
// in the codec's Encode and Decode calls.
func TestBakePayloadFieldsNeverShadowGeneratedCode(t *testing.T) {
	dir := t.TempDir()
	writeConsumerFile(t, dir, "golem.yaml", "entity_schema: schemas/entities\ntypes_schema: schemas/types\ncommand_schema: schemas/commands\nevent_schema: schemas/events\nproto:\n  package: payload\n  out: generated/entities.proto\nintegrations:\n  go-server:\n    out: generated\n    package: generated\n  go-client:\n    out: client\n    package: client\n  csharp-client:\n    out: csharp\n    package: Payload.Generated\n")
	writeConsumerFile(t, dir, "schemas/types/cell.yaml", "type: Cell\nfields:\n  id: { type: int32, tag: 1 }\n")
	writeConsumerFile(t, dir, "schemas/types/plot.yaml", "type: Plot\nfields:\n  cell: { type: int32, tag: 1 }\n  cells: { type: list<Cell>, tag: 2 }\n")
	writeConsumerFile(t, dir, "schemas/entities/thing.yaml", "entity: Thing\nvars:\n  cell: { type: int32, tag: 1 }\n  cells: { type: list<Cell>, tag: 2 }\n  by_id: { type: \"dict<int32, Cell>\", tag: 3 }\n  one: { type: Cell, tag: 4 }\n")
	fields := "fields:\n  b: int32\n  evt: int32\n  se: int32\n  data: int32\n  sid: int32\n  err: int32\n  cell: int32\n  spot: Cell\n"
	writeConsumerFile(t, dir, "schemas/commands/act.yaml", "command: Act\ntarget: entity\nentity_type: Thing\n"+fields)
	writeConsumerFile(t, dir, "schemas/commands/say.yaml", "command: Say\n"+fields)
	writeConsumerFile(t, dir, "schemas/events/hit.yaml", "event: Hit\ntarget: entity\nentity_type: Thing\n"+fields)
	writeConsumerFile(t, dir, "schemas/events/near.yaml", "event: Near\ntarget: entity\nentity_type: Thing\nfoi_only: true\n"+fields)
	writeConsumerFile(t, dir, "schemas/events/note.yaml", "event: Note\ntarget: session\n"+fields)
	writeConsumerFile(t, dir, "schemas/events/all.yaml", "event: All\ntarget: global\n"+fields)
	if err := Bake(dir); err != nil {
		t.Fatal(err)
	}
	writeGoConsumerModule(t, dir, "payload")
	runConsumer(t, dir, "go", "mod", "tidy")
	runConsumer(t, dir, "go", "vet", "./...")

	// The C# codec files with the runtime's reader and writer.
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cs := filepath.Join(dir, "cscheck")
	matches, _ := filepath.Glob(filepath.Join(dir, "csharp", "*Pb.cs"))
	if len(matches) == 0 {
		t.Fatal("no C# codec files generated")
	}
	for _, path := range append(matches, filepath.Join(root, "golem-unity/Runtime/Codec/PbReader.cs"), filepath.Join(root, "golem-unity/Runtime/Codec/PbWriter.cs")) {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		writeConsumerFile(t, cs, filepath.Base(path), string(contents))
	}
	writeConsumerFile(t, cs, "check.csproj", `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><OutputType>Library</OutputType><TargetFramework>net8.0</TargetFramework><Nullable>disable</Nullable><TreatWarningsAsErrors>false</TreatWarningsAsErrors></PropertyGroup></Project>`)
	runConsumer(t, cs, "dotnet", "build", "check.csproj", "--nologo")
}
