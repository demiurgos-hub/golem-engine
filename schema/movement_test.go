package schema

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMovementSample(t *testing.T) {
	var f SchemaFile
	if err := yaml.Unmarshal([]byte("entity: Pawn\nmovement_sample: {}\nvars: {armor: {tag: 1, type: float}, yaw: {tag: 2, type: float}}"), &f); err != nil {
		t.Fatal(err)
	}
	e := BuildEntityData(f, 3, nil)
	if e.MovementMask != 7 {
		t.Fatalf("position mask %x", e.MovementMask)
	}
	f.MovementSample = &MovementSpec{Rotation: &RotationSpec{Yaw: "yaw"}}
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
	e.UpdateTag = 2044
	if err := ValidateEnvelopeTags([]EntityData{e}, nil, nil); err != nil {
		t.Fatal("sampling without a rate must preserve tag 2045", err)
	}
	e.MovementReplicationRate = 20
	if ValidateEnvelopeTags([]EntityData{e}, nil, nil) == nil {
		t.Fatal("reset envelope collision")
	}
	e.MovementReplicationRate = 0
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

func TestMovementRate(t *testing.T) {
	for _, raw := range []string{"0", "-2", "1.5", "20.0", "true", "'20'"} {
		var f SchemaFile
		if yaml.Unmarshal([]byte("movement_replication_rate: "+raw), &f) == nil {
			t.Fatal(raw)
		}
	}
	var f SchemaFile
	if err := yaml.Unmarshal([]byte("entity: Pawn\nmovement_replication_rate: 20"), &f); err != nil {
		t.Fatal(err)
	}
	if validateMovementRate(f) == nil {
		t.Fatal("missing movement_sample")
	}
	f.MovementSample = &MovementSpec{}
	if e := BuildEntityData(f, 2, nil); e.MovementReplicationRate != 20 || e.MovementMask != 3 {
		t.Fatal(e)
	}
	f.Vars = map[string]SchemaVarDef{"movement_replication_rate": {Type: "int32", Tag: 1}}
	if validateMovementRate(f) == nil {
		t.Fatal("setter collision")
	}
	f.MovementReplicationRate = 0
	if validateMovementRate(f) != nil {
		t.Fatal("legacy setter rejected")
	}
}

func TestStructuredMovement(t *testing.T) {
	for _, bad := range []string{"[]", "[yaw]", "{rot: {}}", "{rotation: {}}", "{rotation: {yaw_degrees: x, quaternion: [x,y,z,w]}}", "{rotation: {euler_degrees: [x,y]}}", "{rotation: {quaternion: [x,y,z]}}", "{rotation: {yaw_degrees: [x]}}"} {
		var f SchemaFile
		if yaml.Unmarshal([]byte("movement_sample: "+bad), &f) == nil {
			t.Error(bad)
		}
	}
	f := SchemaFile{Entity: "Body", Vars: map[string]SchemaVarDef{"a": {Tag: 1, Type: "double"}, "b": {Tag: 2, Type: "float"}, "c": {Tag: 3, Type: "float"}, "d": {Tag: 4, Type: "float"}, "moving": {Tag: 5, Type: "bool"}}}
	for _, r := range []*RotationSpec{{Euler: []string{"c", "b", "a"}}, {Quaternion: []string{"c", "b", "a", "d"}}} {
		f.MovementSample = &MovementSpec{Rotation: r, State: []string{"moving"}}
		e := BuildEntityData(f, 3, nil)
		if e.PositionMask != 7 || e.StateMask != 128 || e.RotationFields[0].SnakeName != "c" || e.RotationMask != (1<<len(e.RotationFields)-1)<<3 {
			t.Error(e)
		}
		for _, bad := range []*MovementSpec{{Rotation: &RotationSpec{Yaw: "moving"}}, {Rotation: r, State: []string{"a"}}} {
			if resolveMovement(&e, bad) == nil {
				t.Fatal(bad)
			}
		}
	}
}
