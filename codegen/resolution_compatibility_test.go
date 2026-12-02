package codegen

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/demiurgos-hub/golem-engine/schema"
)

// These hashes were captured before the schema/codec extraction. Ignore only
// comments and whitespace, so changes to emitted operations still need review.
func TestResolutionGeneratedCompatibility(t *testing.T) {
	got := map[string]string{}
	for _, dimensions := range []int{2, 3} {
		pd := resolutionFixture(dimensions)
		root := t.TempDir()
		for _, language := range []string{"go", "js", "cs"} {
			out := filepath.Join(root, language)
			if err := os.MkdirAll(out, 0755); err != nil {
				t.Fatal(err)
			}
			var err error
			switch language {
			case "go":
				err = generateGoProto(out, "github.com/demiurgos-hub/golem-engine/golem", "generated", pd.Entities, pd.Commands, pd.WorldTypes, pd.Events, pd)
			case "js":
				err = generateJSProto(out, "golem-engine", pd.Entities, pd.Commands, pd.WorldTypes, pd.Events, pd)
			case "cs":
				err = generateCSharpProto(out, "GolemEngine.Unity", "Generated", pd.Entities, pd.Commands, pd.WorldTypes, pd.Events, pd)
			}
			if err != nil {
				t.Fatal(err)
			}
			files, err := os.ReadDir(out)
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range files {
				data, err := os.ReadFile(filepath.Join(out, file.Name()))
				if err != nil {
					t.Fatal(err)
				}
				got[fmt.Sprintf("%d/%s/%s", dimensions, language, file.Name())] = sourceCompatibilityHash(string(data))
			}
		}
		for _, name := range []string{"proto/entities.proto.tmpl", "go_server/server.go.tmpl", "csharp/client.cs.tmpl"} {
			tmpl, err := loadEmbeddedTemplate("templates/" + name)
			if err != nil {
				t.Fatal(err)
			}
			var b bytes.Buffer
			var data any = pd.Entities[0]
			if strings.HasPrefix(name, "proto/") {
				data = pd
			}
			if err := tmpl.Execute(&b, data); err != nil {
				t.Fatal(err)
			}
			got[fmt.Sprintf("%d/%s", dimensions, name)] = sourceCompatibilityHash(b.String())
		}
		got[fmt.Sprintf("%d/fingerprint", dimensions)] = ComputeSchemaFingerprint(pd.Entities)
	}
	path := filepath.Join("testdata", "resolution-baseline.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("baseline entries: got %d, want %d", len(got), len(want))
	}
	for name, hash := range got {
		if hash != want[name] {
			t.Errorf("generated operations changed for %s: got %s, want %s", name, hash, want[name])
		}
	}
}

func sourceCompatibilityHash(source string) string {
	source = regexp.MustCompile(`(?m)//[^\n]*`).ReplaceAllString(source, "")
	source = regexp.MustCompile(`\s+`).ReplaceAllString(source, "")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
}

func resolutionFixture(dimensions int) schema.ProtoTemplateData {
	return buildResolutionFixture(dimensions, true)
}

// buildResolutionFixture builds the fixture; without singleCustomVars it is
// the fixture as it was before vars could hold one custom type value (no
// MoveAck type, no ack, plan or origin var).
func buildResolutionFixture(dimensions int, singleCustomVars bool) schema.ProtoTemplateData {
	typeFiles := []schema.TypeSchemaFile{
		{Type: "Item", Fields: map[string]schema.TypeFieldDef{
			"id": {Type: "int32", Tag: 1}, "label": {Type: "string", Tag: 3}, "value": {Type: "float", Tag: 5},
		}},
		{Type: "Patch", Fields: map[string]schema.TypeFieldDef{
			"id": {Type: "int32", Tag: 1}, "data": {Type: "bytes", Tag: 2}, "chunks": {Type: "list<bytes>", Tag: 3},
		}},
		// Recipe nests Stack once and in a list, beside scalar lists.
		{Type: "Recipe", Fields: map[string]schema.TypeFieldDef{
			"id": {Type: "int32", Tag: 1}, "name": {Type: "string", Tag: 2}, "inputs": {Type: "list<Stack>", Tag: 3},
			"output": {Type: "Stack", Tag: 4}, "tags": {Type: "list<string>", Tag: 5}, "weights": {Type: "list<float>", Tag: 6},
		}},
		{Type: "Stack", Fields: map[string]schema.TypeFieldDef{
			"item_id": {Type: "int32", Tag: 1}, "count": {Type: "uint32", Tag: 2},
		}},
		// Serial holds 64-bit integers, whose catalog text must load exactly.
		{Type: "Serial", Fields: map[string]schema.TypeFieldDef{
			"id": {Type: "uint64", Tag: 1}, "offset": {Type: "int64", Tag: 2},
		}},
	}
	if singleCustomVars {
		// MoveAck is held whole by an owner-only entity var.
		typeFiles = append(typeFiles, schema.TypeSchemaFile{Type: "MoveAck", Fields: map[string]schema.TypeFieldDef{
			"input_seq": {Type: "uint32", Tag: 1}, "x": {Type: "float", Tag: 2}, "y": {Type: "float", Tag: 3},
		}})
	}
	customTypes, err := schema.ResolveCustomTypes(typeFiles)
	if err != nil {
		panic(err)
	}
	types := map[string]schema.CustomTypeData{}
	for _, ct := range customTypes {
		types[ct.Name] = ct
	}
	explicit := 8
	actorVars := map[string]schema.SchemaVarDef{
		"health": {Type: "sint32", Tag: 1}, "secret": {Type: "string", Tag: 3, Visibility: "owner"},
		"token": {Type: "string", Tag: 5, Sync: "once", Visibility: "owner"},
		"items": {Type: "list<Item>", Tag: 7}, "scores": {Type: "dict<string, int32>", Tag: 8},
		"labels": {Type: "list<string>", Tag: 9}, "flags": {Type: "list<bool>", Tag: 10},
		"blob": {Type: "bytes", Tag: 11}, "secret_blob": {Type: "bytes", Tag: 12, Visibility: "owner"},
		"seed": {Type: "bytes", Tag: 13, Sync: "once"}, "chunks": {Type: "list<bytes>", Tag: 14},
		"named_blobs": {Type: "dict<string, bytes>", Tag: 15}, "patches": {Type: "list<Patch>", Tag: 16},
		"recipes": {Type: "list<Recipe>", Tag: 17},
	}
	if singleCustomVars {
		// Single custom-type vars: owner-only, with nested types and lists, and once.
		actorVars["ack"] = schema.SchemaVarDef{Type: "MoveAck", Tag: 18, Visibility: "owner"}
		actorVars["plan"] = schema.SchemaVarDef{Type: "Recipe", Tag: 19}
		actorVars["origin"] = schema.SchemaVarDef{Type: "Stack", Tag: 20, Sync: "once"}
	}
	actor := schema.BuildEntityData(schema.SchemaFile{Entity: "Actor", Vars: actorVars}, dimensions, types)
	actor.GoPackage = "generated"
	actor.GolemImport = "github.com/demiurgos-hub/golem-engine/golem"
	beacon := schema.BuildEntityData(schema.SchemaFile{Entity: "Beacon", Tag: &explicit, SnapshotReuse: true}, dimensions, types)
	move := schema.BuildCommandData(schema.CommandSchemaFile{Command: "Move", Target: "entity", EntityType: "Actor", Fields: map[string]schema.CommandFieldDef{
		"speed": {Type: "float"}, "item": {Type: "Item"}, "blob": {Type: "bytes"}, "upgrade": {Type: "Patch"}, "yield": {Type: "Stack"},
	}}, types)
	ping := schema.BuildCommandData(schema.CommandSchemaFile{Command: "Ping"}, types)
	// Clients encode Craft: its recipe holds a string list.
	craft := schema.BuildCommandData(schema.CommandSchemaFile{Command: "Craft", Fields: map[string]schema.CommandFieldDef{
		"recipe": {Type: "Recipe"}, "patch": {Type: "Patch"},
	}}, types)
	hit := schema.BuildEventData(schema.EventSchemaFile{Event: "Hit", Target: "entity", EntityType: "Actor", Fields: map[string]schema.EventFieldDef{
		"amount": {Type: "int32"}, "item": {Type: "Item"}, "blob": {Type: "bytes"}, "patch": {Type: "Patch"}, "recipe": {Type: "Recipe"},
	}}, types)
	notice := schema.BuildEventData(schema.EventSchemaFile{Event: "Notice", Target: "global"}, types)
	world := schema.BuildWorldTypeData(schema.WorldSchemaFile{World: "Arena", Fields: map[string]schema.WorldFieldDef{
		"names": {Type: "list<string>"}, "items": {Type: "dict<string, Item>"}, "counts": {Type: "list<int32>"},
		"raw": {Type: "bytes"}, "layers": {Type: "list<bytes>"}, "patches": {Type: "dict<string, Patch>"},
	}}, types)
	catalog := schema.BuildWorldTypeData(schema.WorldSchemaFile{World: "Catalog", Source: &schema.WorldSourceDef{Format: "catalog", File: "items.yaml", Type: "Item", Key: "id"}}, types)
	recipes := schema.BuildWorldTypeData(schema.WorldSchemaFile{World: "Recipes", Source: &schema.WorldSourceDef{Format: "catalog", File: "recipes.yaml", Type: "Recipe", Key: "id"}}, types)
	serials := schema.BuildWorldTypeData(schema.WorldSchemaFile{World: "Serials", Source: &schema.WorldSourceDef{Format: "catalog", File: "serials.yaml", Type: "Serial", Key: "id"}}, types)
	return schema.BuildProtoData(&schema.Config{Simulation: schema.SimulationConfig{Dimensions: dimensions}}, []schema.EntityData{actor, beacon}, []schema.CommandData{move, ping, craft}, []schema.WorldTypeData{world, catalog, recipes, serials}, customTypes, []schema.EventData{hit, notice})
}
