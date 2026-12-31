package schema

import "fmt"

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
