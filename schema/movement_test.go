package schema

import (
	"gopkg.in/yaml.v3"
	"testing"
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
