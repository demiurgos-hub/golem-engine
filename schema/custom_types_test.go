package schema

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func recipeTypeFiles() []TypeSchemaFile {
	return []TypeSchemaFile{
		{Type: "Recipe", Fields: map[string]TypeFieldDef{
			"id": {Type: "int32", Tag: 1}, "inputs": {Type: "list<Stack>", Tag: 2},
			"output": {Type: "Stack", Tag: 3}, "tags": {Type: "list<string>", Tag: 4},
		}},
		{Type: "Stack", Fields: map[string]TypeFieldDef{"item_id": {Type: "int32", Tag: 1}, "count": {Type: "uint32", Tag: 2}}},
	}
}

func TestResolveCustomTypesNestedFields(t *testing.T) {
	types, err := ResolveCustomTypes(recipeTypeFiles())
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != 2 || types[0].Name != "Recipe" || types[1].Name != "Stack" {
		t.Fatalf("types: %+v", types)
	}
	fields := map[string]CustomFieldInfo{}
	for _, f := range types[0].Fields {
		fields[f.SnakeName] = f
	}
	inputs := fields["inputs"]
	if !inputs.IsRepeated || !inputs.ElemIsCustom || inputs.ElemProtoType != "Stack" || inputs.ProtoType != "" ||
		inputs.GoType != "[]Stack" || inputs.TSType != "Stack[]" || inputs.CSType != "List<Stack>" || inputs.TSDefault != "[]" || inputs.Collection.CustomType.Name != "Stack" {
		t.Fatalf("inputs: %+v", inputs)
	}
	output := fields["output"]
	if !output.IsCustom || output.ProtoType != "Stack" || output.GoType != "Stack" || output.TSDefault != "{ itemId: 0, count: 0 }" || output.CSDefault != "new Stack()" {
		t.Fatalf("output: %+v", output)
	}
	tags := fields["tags"]
	if !tags.IsRepeated || tags.ElemIsCustom || tags.GoType != "[]string" || tags.TSType != "string[]" {
		t.Fatalf("tags: %+v", tags)
	}
	if got := types[0].TSDefault(); got != "{ id: 0, inputs: [], output: { itemId: 0, count: 0 }, tags: [] }" {
		t.Fatalf("Recipe default: %s", got)
	}
}

func TestResolveCustomTypesRejects(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []TypeSchemaFile
		want  string
	}{
		{"unknown", []TypeSchemaFile{{Type: "A", Fields: map[string]TypeFieldDef{"b": {Type: "list<Missing>", Tag: 1}}}}, `custom type "A": field "b": unknown type "list<Missing>"`},
		{"self", []TypeSchemaFile{{Type: "A", Fields: map[string]TypeFieldDef{"next": {Type: "A", Tag: 1}}}}, `custom type "A" contains itself: A -> A`},
		{"cycle", []TypeSchemaFile{
			{Type: "A", Fields: map[string]TypeFieldDef{"b": {Type: "list<B>", Tag: 1}}},
			{Type: "B", Fields: map[string]TypeFieldDef{"a": {Type: "A", Tag: 1}}},
		}, `custom type "A" contains itself: A -> B -> A`},
		{"dict", []TypeSchemaFile{{Type: "A", Fields: map[string]TypeFieldDef{"m": {Type: "dict<string, int32>", Tag: 1}}}}, "dict fields are not supported"},
		{"nested list", []TypeSchemaFile{{Type: "A", Fields: map[string]TypeFieldDef{"m": {Type: "list<list<int32>>", Tag: 1}}}}, "nested collections are not supported"},
		{"no tag", []TypeSchemaFile{{Type: "A", Fields: map[string]TypeFieldDef{"m": {Type: "int32"}}}}, `field "m": tag is required`},
	} {
		if _, err := ResolveCustomTypes(tc.files); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestLoadCustomTypesResolvesAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("recipe.yaml", "type: Recipe\nfields:\n  inputs: { type: list<Stack>, tag: 1 }\n  output: { type: Stack, tag: 2 }\n")
	write("stack.yaml", "type: Stack\nfields:\n  item_id: { type: int32, tag: 1 }\n")
	types, err := LoadCustomTypes(dir)
	if err != nil || len(types) != 2 || !types[0].Fields[0].ElemIsCustom || !types[0].Fields[1].IsCustom {
		t.Fatalf("types: %+v %v", types, err)
	}
	write("loop.yaml", "type: Loop\nfields:\n  self: { type: list<Loop>, tag: 1 }\n")
	if _, err := LoadCustomTypes(dir); err == nil || !strings.Contains(err.Error(), "contains itself") {
		t.Fatalf("cycle across files: %v", err)
	}
}

func TestNestedCustomTypesInPayloadsAndCatalogs(t *testing.T) {
	resolved, err := ResolveCustomTypes(append(recipeTypeFiles(),
		TypeSchemaFile{Type: "Blob", Fields: map[string]TypeFieldDef{"id": {Type: "int32", Tag: 1}, "inner": {Type: "Raw", Tag: 2}}},
		TypeSchemaFile{Type: "Raw", Fields: map[string]TypeFieldDef{"data": {Type: "list<bytes>", Tag: 1}}},
	))
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]CustomTypeData{}
	for _, ct := range resolved {
		types[ct.Name] = ct
	}

	// JS and C# clients frame string list elements differently from what the
	// Go server reads, so commands cannot carry them; events can.
	if _, err := resolvePayloadFields("command", "Craft", "session", map[string]payloadFieldDef{"recipe": {Type: "Recipe"}}, types); err == nil || !strings.Contains(err.Error(), "list of strings or bytes") {
		t.Fatalf("command with a string list: %v", err)
	}
	if _, err := resolvePayloadFields("command", "Craft", "session", map[string]payloadFieldDef{"cost": {Type: "Stack"}}, types); err != nil {
		t.Fatalf("command with a flat nested type: %v", err)
	}
	fields, err := resolvePayloadFields("event", "Crafted", "session", map[string]payloadFieldDef{"recipe": {Type: "Recipe"}}, types)
	if err != nil || fields[0].TSDefault != types["Recipe"].TSDefault() {
		t.Fatalf("event with a nested type: %+v %v", fields, err)
	}

	if _, err := ResolveCatalog("Recipes", &WorldSourceDef{Format: "catalog", Type: "Recipe", Key: "id"}, types); err != nil {
		t.Fatalf("nested catalog: %v", err)
	}
	for key, want := range map[string]string{"output": "must be a scalar field", "inputs": "must be a scalar field"} {
		if _, err := ResolveCatalog("Recipes", &WorldSourceDef{Format: "catalog", Type: "Recipe", Key: key}, types); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("key %q: %v", key, err)
		}
	}
	if _, err := ResolveCatalog("Blobs", &WorldSourceDef{Format: "catalog", Type: "Blob"}, types); err == nil || !strings.Contains(err.Error(), `bytes field "data" (in "Raw")`) {
		t.Fatalf("nested bytes in a catalog: %v", err)
	}
}
