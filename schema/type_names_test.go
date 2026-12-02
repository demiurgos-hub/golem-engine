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

// Every world type's Load<World>Data loader is a generated name.
func TestResolveProtoDataRejectsCustomTypesNamedLikeLoaders(t *testing.T) {
	actor := BuildEntityData(SchemaFile{Entity: "Actor", Vars: map[string]SchemaVarDef{"hp": {Type: "int32", Tag: 1}}}, 2, nil)
	item := CustomTypeData{Name: "Item", Fields: []CustomFieldInfo{{SnakeName: "id", GoName: "Id", FieldName: "id", GoType: "int32", ProtoType: "int32", ProtoTag: 1}}}
	types := map[string]CustomTypeData{"Item": item}
	items := BuildWorldTypeData(WorldSchemaFile{World: "Items", Source: &WorldSourceDef{Format: "catalog", File: "items.yaml", Type: "Item", Key: "id"}}, types)
	clash := CustomTypeData{Name: "Load" + items.DataName, Fields: item.Fields}
	_, err := ResolveProtoData(&Config{Simulation: SimulationConfig{Dimensions: 2}}, []EntityData{actor}, nil, []WorldTypeData{items}, []CustomTypeData{item, clash}, nil)
	if err == nil || !strings.Contains(err.Error(), "clashes with a generated name of world Items") {
		t.Fatalf("custom type %q: %v", clash.Name, err)
	}
}

// Vars cannot take the snapshot-reuse methods of generated entities.
func TestReservedSnapshotReuseMethods(t *testing.T) {
	for _, name := range []string{"reusable_snapshot_record", "snapshot_record_epoch"} {
		err := checkReservedGeneratedNames("Tile", 2, map[string]SchemaVarDef{name: {Type: "int32", Tag: 1}}, true)
		if err == nil || !strings.Contains(err.Error(), "clashes with generated method") {
			t.Errorf("var %q: %v", name, err)
		}
	}
}

func TestBoolCatalogKeyRejected(t *testing.T) {
	flag := CustomTypeData{Name: "Flag", Fields: []CustomFieldInfo{{SnakeName: "on", GoName: "On", FieldName: "on", GoType: "bool", TSType: "boolean", CSType: "bool", ProtoType: "bool", ProtoTag: 1}}}
	_, err := ResolveCatalog("Flags", &WorldSourceDef{Format: "catalog", File: "flags.yaml", Type: "Flag", Key: "on"}, map[string]CustomTypeData{"Flag": flag})
	if err == nil || !strings.Contains(err.Error(), "is a bool") {
		t.Fatalf("bool catalog key: %v", err)
	}
}

func TestCustomTypeReservedTagsRejected(t *testing.T) {
	for _, tag := range []int{19000, 19999} {
		_, err := ResolveCustomTypes([]TypeSchemaFile{{Type: "Item", Fields: map[string]TypeFieldDef{"id": {Type: "int32", Tag: tag}}}})
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("tag %d: %v", tag, err)
		}
	}
}

func TestBoolMapKeyRejected(t *testing.T) {
	if _, err := resolveCollection("dict<bool, bytes>", nil, scalarFirst); err == nil || !strings.Contains(err.Error(), `map key type "bool"`) {
		t.Fatalf("dict<bool, bytes>: %v", err)
	}
}

// Protocol message names must be protobuf identifiers. Starting with a letter
// also keeps names with a leading underscore free for generated helpers.
func TestResolveProtoDataRejectsNamesThatAreNotProtoIdentifiers(t *testing.T) {
	actor := BuildEntityData(SchemaFile{Entity: "Actor", Vars: map[string]SchemaVarDef{"hp": {Type: "int32", Tag: 1}}}, 2, nil)
	for _, name := range []string{"_golemCloneList", "_Item", "9Item", "Ité"} {
		typ := CustomTypeData{Name: name, Fields: []CustomFieldInfo{{SnakeName: "id", GoName: "Id", FieldName: "id", GoType: "int32", ProtoType: "int32", ProtoTag: 1}}}
		_, err := ResolveProtoData(&Config{Simulation: SimulationConfig{Dimensions: 2}}, []EntityData{actor}, nil, nil, []CustomTypeData{typ}, nil)
		if err == nil || !strings.Contains(err.Error(), "not a protobuf identifier") {
			t.Errorf("custom type %q: %v", name, err)
		}
	}
	entity := BuildEntityData(SchemaFile{Entity: "_Actor", Vars: map[string]SchemaVarDef{"hp": {Type: "int32", Tag: 1}}}, 2, nil)
	if _, err := ResolveProtoData(&Config{Simulation: SimulationConfig{Dimensions: 2}}, []EntityData{entity}, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "not a protobuf identifier") {
		t.Errorf("entity _Actor: %v", err)
	}
	for _, name := range []string{"item", "Item_2", "a"} {
		typ := CustomTypeData{Name: name}
		if _, err := ResolveProtoData(&Config{Simulation: SimulationConfig{Dimensions: 2}}, []EntityData{actor}, nil, nil, []CustomTypeData{typ}, nil); err != nil {
			t.Errorf("custom type %q: %v", name, err)
		}
	}
}

// Names that would break the generated Go are rejected: a custom type named
// like any predeclared identifier (len shadows the builtin every codec
// calls), a var whose camelCase field is a Go keyword, and command or event
// fields named like a Go keyword or like a parameter or package the
// generated sender already uses.
func TestNamesThatWouldBreakGeneratedGo(t *testing.T) {
	for _, name := range []string{"len", "append", "make", "new", "copy", "panic", "nil", "int32"} {
		_, err := ResolveCustomTypes([]TypeSchemaFile{{Type: name, Fields: map[string]TypeFieldDef{"id": {Type: "int32", Tag: 1}}}})
		if err == nil || !strings.Contains(err.Error(), "built-in Go") {
			t.Errorf("custom type %q: %v", name, err)
		}
	}
	for _, name := range []string{"type", "map", "func", "range"} {
		err := checkReservedGeneratedNames("Thing", 2, map[string]SchemaVarDef{name: {Type: "int32", Tag: 1}}, false)
		if err == nil || !strings.Contains(err.Error(), "Go keyword") {
			t.Errorf("var %q: %v", name, err)
		}
	}
	thing := BuildEntityData(SchemaFile{Entity: "Thing", Vars: map[string]SchemaVarDef{"hp": {Type: "int32", Tag: 1}}}, 2, nil)
	for field, want := range map[string]string{"type": "Go keyword", "client": "already uses", "data": ""} {
		cmd := BuildCommandData(CommandSchemaFile{Command: "Act", Target: "entity", EntityType: "Thing", Fields: map[string]CommandFieldDef{field: {Type: "int32"}}}, nil)
		err := ValidateCommands([]CommandData{cmd}, []EntityData{thing})
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("command field %q: %v, want %q", field, err, want)
		}
	}
	for field, want := range map[string]string{"map": "Go keyword", "golem": "already uses", "errors": "already uses", "sessionID": "already uses", "data": "", "b": ""} {
		ev := BuildEventData(EventSchemaFile{Event: "Hit", Target: "global", Fields: map[string]EventFieldDef{field: {Type: "int32"}}}, nil)
		err := ValidateEvents([]EventData{ev}, []EntityData{thing})
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("event field %q: %v, want %q", field, err, want)
		}
	}
}
