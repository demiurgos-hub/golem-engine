package collision

import (
	"math"
	"testing"
)

func TestTransferValidation(t *testing.T) {
	valid := Transfer{Members: []TransferMember{{ID: 1}, {ID: 2}}, Teleport: true, Angle: 0.5}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for i, m := range []Transfer{
		{Members: []TransferMember{{ID: 1}, {ID: 1}}},
		{Members: []TransferMember{{Position: Vec2{Y: math.NaN()}}}},
		{Teleport: true, Translation: Vec2{X: math.Inf(1)}},
		{Angle: 1}, {Teleport: true, Angle: math.NaN()},
		{MaxPenetration: -1}, {MaxPenetration: math.Inf(1)},
	} {
		if m.Validate() == nil {
			t.Fatalf("accepted invalid transfer %d", i)
		}
	}
}
