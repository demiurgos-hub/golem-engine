package schema

import (
	"strings"
	"testing"
)

func TestResolveCustomTypesRejectsBuiltInNames(t *testing.T) {
	for name, want := range map[string]string{
		"int32":   "built-in Go type",
		"string":  "built-in Go type",
		"float":   "scalar type",
		"bytes":   "scalar type",
		"error":   "built-in Go type",
		"My-Type": "must be an identifier",
	} {
		_, err := ResolveCustomTypes([]TypeSchemaFile{{Type: name, Fields: map[string]TypeFieldDef{"id": {Type: "int32", Tag: 1}}}})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("type %q: %v, want %q", name, err, want)
		}
	}
	if _, err := ResolveCustomTypes([]TypeSchemaFile{{Type: "Item", Fields: map[string]TypeFieldDef{"id": {Type: "int32", Tag: 1}}}}); err != nil {
		t.Fatalf("Item: %v", err)
	}
}

func TestResolveProtoDataRejectsCustomTypesNamedLikeGeneratedCode(t *testing.T) {
	actor := BuildEntityData(SchemaFile{Entity: "Actor", Vars: map[string]SchemaVarDef{"hp": {Type: "int32", Tag: 1}}}, 2, nil)
	craft := BuildCommandData(CommandSchemaFile{Command: "Craft"}, nil)
	for _, name := range []string{"SyncedActor", "NewSyncedActor", "RegisterActorWrapper", "BuildCraftCommand", "SendCraft", "SendCraftOrdered", "Runtime", "EntityManager"} {
		typ := CustomTypeData{Name: name, Fields: []CustomFieldInfo{{SnakeName: "id", GoName: "Id", FieldName: "id", GoType: "int32", ProtoType: "int32", ProtoTag: 1}}}
		_, err := ResolveProtoData(&Config{Simulation: SimulationConfig{Dimensions: 2}}, []EntityData{actor}, []CommandData{craft}, nil, []CustomTypeData{typ}, nil)
		if err == nil || !strings.Contains(err.Error(), "clashes with a generated name") {
			t.Errorf("custom type %q: %v", name, err)
		}
	}
	typ := CustomTypeData{Name: "Item"}
	if _, err := ResolveProtoData(&Config{Simulation: SimulationConfig{Dimensions: 2}}, []EntityData{actor}, []CommandData{craft}, nil, []CustomTypeData{typ}, nil); err != nil {
		t.Fatalf("Item: %v", err)
	}
}

func TestBoolMapKeyRejected(t *testing.T) {
	if _, err := resolveCollection("dict<bool, bytes>", nil, scalarFirst); err == nil || !strings.Contains(err.Error(), `map key type "bool"`) {
		t.Fatalf("dict<bool, bytes>: %v", err)
	}
}
