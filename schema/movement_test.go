package schema

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMovementSample(t *testing.T) {
	var f SchemaFile
	if err := yaml.Unmarshal([]byte("entity: Pawn\nmovement_sample: []\nvars: {armor: {tag: 1, type: float}, yaw: {tag: 2, type: float}}"), &f); err != nil {
		t.Fatal(err)
	}
	e := BuildEntityData(f, 3, nil)
	if e.MovementMask != 7 {
		t.Fatalf("position mask %x", e.MovementMask)
	}
	f.MovementSample = []string{"yaw"}
	e = BuildEntityData(f, 3, nil)
	if e.MovementMask != 23 {
		t.Fatalf("position+yaw mask %x", e.MovementMask)
	}
	for _, bad := range [][]string{{"pos_x"}, {"missing"}, {"yaw", "yaw"}} {
		if _, err := movementMask(e, bad); err == nil {
			t.Fatal(bad)
		}
	}
	e.TickVars[1].OwnerOnly = true
	if _, err := movementMask(e, []string{"yaw"}); err == nil {
		t.Fatal("private field")
	}
	e.UpdateTag = 2045
	if ValidateEnvelopeTags([]EntityData{e}, nil, nil) == nil {
		t.Fatal("timing envelope collision")
	}
	e.MovementMask = 0
	if ValidateEnvelopeTags([]EntityData{e}, nil, nil) != nil {
		t.Fatal("legacy tag")
	}
}

func TestMovementHelperNames(t *testing.T) {
	for _, name := range []string{"MovementUpdate", "MovementListener", "HeldMovement"} {
		pd := ProtoTemplateData{CustomTypes: []CustomTypeData{{Name: name}}}
		if err := validateCustomTypeNames(pd); err != nil {
			t.Fatal(err)
		}
		pd.Entities = []EntityData{{Name: "Pawn", MovementMask: 3}}
		if err := validateCustomTypeNames(pd); err == nil {
			t.Fatal(name)
		}
	}
}

func TestMovementUnsupportedFields(t *testing.T) {
	for _, v := range []VarInfo{{IsRepeated: true}, {IsMap: true}, {IsCustom: true}, {GoType: "[]byte", ProtoType: "bytes"}} {
		v.BitIndex, v.SnakeName = 2, "field"
		if _, err := movementMask(EntityData{Dimensions: 2, TickVars: []VarInfo{v}}, []string{"field"}); err == nil {
			t.Fatal(v)
		}
	}
	if _, err := movementMask(EntityData{Dimensions: 2, OnceVars: []VarInfo{{SnakeName: "once"}}}, []string{"once"}); err == nil {
		t.Fatal("once")
	}
	if _, err := movementMask(EntityData{Dimensions: 2, TickVars: make([]VarInfo, 63)}, []string{}); err == nil {
		t.Fatal("65 bits")
	}
}
