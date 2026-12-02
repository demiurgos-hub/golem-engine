package codegen

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/demiurgos-hub/golem-engine/schema"
)

// fingerprintEntity builds a Player entity whose vars may use the custom
// types MoveAck (sequence typed seqType) and Stack (inside Wrapper).
func fingerprintEntity(t *testing.T, seqType, countType, ackName string, vars map[string]schema.SchemaVarDef) []schema.EntityData {
	t.Helper()
	resolved, err := schema.ResolveCustomTypes([]schema.TypeSchemaFile{
		{Type: ackName, Fields: map[string]schema.TypeFieldDef{"sequence": {Type: seqType, Tag: 1}, "x": {Type: "float", Tag: 2}}},
		{Type: "Stack", Fields: map[string]schema.TypeFieldDef{"count": {Type: countType, Tag: 1}}},
		{Type: "Wrapper", Fields: map[string]schema.TypeFieldDef{"stacks": {Type: "list<Stack>", Tag: 1}, "top": {Type: "Stack", Tag: 2}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]schema.CustomTypeData{}
	for _, ct := range resolved {
		types[ct.Name] = ct
	}
	return []schema.EntityData{schema.BuildEntityData(schema.SchemaFile{Entity: "Player", Vars: vars}, 2, types)}
}

// A changed field type inside a custom type a var holds, alone, in a list or
// dict, or nested deeper, changes the fingerprint; renaming the type does not.
func TestFingerprintCoversCustomTypeLayouts(t *testing.T) {
	for _, varType := range []string{"MoveAck", "list<MoveAck>", "dict<string, MoveAck>"} {
		vars := map[string]schema.SchemaVarDef{"ack": {Type: varType, Tag: 1}}
		before := ComputeSchemaFingerprint(fingerprintEntity(t, "uint32", "uint32", "MoveAck", vars))
		after := ComputeSchemaFingerprint(fingerprintEntity(t, "int32", "uint32", "MoveAck", vars))
		if before == after {
			t.Errorf("%s: changing MoveAck.sequence from uint32 to int32 kept the fingerprint", varType)
		}
		renamedVars := map[string]schema.SchemaVarDef{"ack": {Type: strings.ReplaceAll(varType, "MoveAck", "Ack"), Tag: 1}}
		if renamed := ComputeSchemaFingerprint(fingerprintEntity(t, "uint32", "uint32", "Ack", renamedVars)); renamed != before {
			t.Errorf("%s: renaming the type changed the fingerprint", varType)
		}
	}
	for _, varType := range []string{"Wrapper", "list<Wrapper>"} {
		vars := map[string]schema.SchemaVarDef{"w": {Type: varType, Tag: 1}}
		if ComputeSchemaFingerprint(fingerprintEntity(t, "uint32", "uint32", "MoveAck", vars)) == ComputeSchemaFingerprint(fingerprintEntity(t, "uint32", "sint32", "MoveAck", vars)) {
			t.Errorf("%s: changing a nested Stack.count type kept the fingerprint", varType)
		}
	}
}

// Schemas whose vars hold no custom type keep the fingerprint the formula
// has always produced.
func TestFingerprintUnchangedWithoutCustomTypeVars(t *testing.T) {
	vars := map[string]schema.SchemaVarDef{
		"hp": {Type: "int32", Tag: 1}, "name": {Type: "string", Tag: 2, Sync: "once"},
		"blob": {Type: "bytes", Tag: 3}, "tags": {Type: "list<string>", Tag: 4}, "scores": {Type: "dict<string, int32>", Tag: 5},
	}
	entities := fingerprintEntity(t, "uint32", "uint32", "MoveAck", vars)
	legacy := "implicit-position:float32\nPlayer\n1:int32\n2:string\n3:bytes\n4:\n5:\n"
	if got, want := ComputeSchemaFingerprint(entities), fmt.Sprintf("%x", sha256.Sum256([]byte(legacy))); got != want {
		t.Fatalf("fingerprint %s, want the legacy %s", got, want)
	}
}
