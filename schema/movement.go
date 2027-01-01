package schema

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// MovementRate is the optional server movement publication frequency in Hz.
type MovementRate int

// UnmarshalYAML rejects explicit zero, fractional and non-numeric rates.
func (r *MovementRate) UnmarshalYAML(n *yaml.Node) error {
	var hz int
	if n.ShortTag() != "!!int" || n.Decode(&hz) != nil || hz <= 0 {
		return fmt.Errorf("movement_replication_rate must be a positive integer in Hz")
	}
	*r = MovementRate(hz)
	return nil
}

func validateMovementRate(sf SchemaFile) error {
	if sf.MovementReplicationRate == 0 {
		return nil
	}
	if sf.MovementReplicationRate < 0 || sf.MovementSample == nil {
		return fmt.Errorf("entity %q: movement_replication_rate requires movement_sample and a positive rate", sf.Entity)
	}
	for _, k := range SortedKeys(sf.Vars) {
		name := SnakeToPascal(k)
		for _, method := range []string{"SetMovementReplicationRate", "ResetMovementReplicationRate", "ForceMovementSample", "ResetMovementInterpolation"} {
			if name == method || "Set"+name == method {
				return fmt.Errorf("entity %q: var %q clashes with generated method %s", sf.Entity, k, method)
			}
		}
	}
	return nil
}

// An explicit empty list samples position alone. Resolve bits after sorting
// tick variables, exactly as the delta encoder does.
func movementMask(e EntityData, fields []string) (uint64, error) {
	if fields == nil {
		return 0, nil
	}
	if e.Dimensions+len(e.TickVars) > 64 {
		return 0, fmt.Errorf("entity %q: movement_sample requires a 64-bit delta mask", e.Name)
	}
	mask := uint64(1)<<e.Dimensions - 1
	for _, name := range fields {
		var bit uint64
		for _, v := range e.TickVars {
			if v.SnakeName == name && !v.OwnerOnly && !v.IsCustom && !v.IsMap && !v.IsRepeated && !v.IsBytes() {
				bit = 1 << v.BitIndex
				break
			}
		}
		if bit == 0 || mask&bit != 0 {
			return 0, fmt.Errorf("entity %q: movement_sample %q must name a unique public tick scalar", e.Name, name)
		}
		mask |= bit
	}
	return mask, nil
}
