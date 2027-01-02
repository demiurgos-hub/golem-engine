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
	if sf.MovementReplicationRate == 0 && sf.MovementSample == nil {
		return nil
	}
	if sf.MovementReplicationRate < 0 || sf.MovementSample == nil {
		return fmt.Errorf("entity %q: movement_replication_rate requires movement_sample and a positive rate", sf.Entity)
	}
	for _, k := range SortedKeys(sf.Vars) {
		name := SnakeToPascal(k)
		for _, method := range []string{"SetMovementReplicationRate", "ResetMovementReplicationRate", "ForceMovementSample", "ForceRotationSample", "StopTranslation", "ResetMovementInterpolation"} {
			if name == method || "Set"+name == method {
				return fmt.Errorf("entity %q: var %q clashes with generated method %s", sf.Entity, k, method)
			}
		}
	}
	return nil
}

// MovementSpec binds implicit position, optional rotation and supplemental state.
type MovementSpec struct {
	Rotation *RotationSpec `yaml:"rotation,omitempty"`
	State    []string      `yaml:"state,omitempty"`
}

// RotationSpec selects exactly one rotation representation in component order.
type RotationSpec struct {
	Yaw        string   `yaml:"yaw_degrees,omitempty"`
	Euler      []string `yaml:"euler_degrees,omitempty"`
	Quaternion []string `yaml:"quaternion,omitempty"`
}

// UnmarshalYAML rejects obsolete lists and misspelled bindings before baking.
func (m *MovementSpec) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("movement_sample requires a mapping, migrate lists to {rotation: {yaw_degrees: yaw}, state: [motion_state]} or {} for position alone")
	}
	for i := 0; i < len(n.Content); i += 2 {
		k, v := n.Content[i].Value, n.Content[i+1]
		switch k {
		case "rotation":
			if v.Kind != yaml.MappingNode || len(v.Content) != 2 {
				return fmt.Errorf("movement_sample.rotation requires exactly one representation")
			}
			key, fields := v.Content[0].Value, v.Content[1]
			count, ok := map[string]int{"yaw_degrees": 1, "euler_degrees": 3, "quaternion": 4}[key]
			if !ok || (count == 1 && (fields.Kind != yaml.ScalarNode || fields.ShortTag() != "!!str" || fields.Value == "")) || (count > 1 && (fields.Kind != yaml.SequenceNode || len(fields.Content) != count)) {
				return fmt.Errorf("invalid movement_sample.rotation %q, use yaw_degrees, euler_degrees [x,y,z] or quaternion [x,y,z,w]", key)
			}
		case "state":
			if v.Kind != yaml.SequenceNode {
				return fmt.Errorf("movement_sample.state requires a list")
			}
		default:
			return fmt.Errorf("unknown movement_sample key %q", k)
		}
	}
	type raw MovementSpec
	return n.Decode((*raw)(m))
}

func resolveMovement(e *EntityData, spec *MovementSpec) error {
	if spec == nil {
		return nil
	}
	e.PositionMask = uint64(1)<<e.Dimensions - 1
	var fields []string
	if r := spec.Rotation; r != nil {
		switch {
		case r.Yaw != "" && r.Euler == nil && r.Quaternion == nil:
			e.RotationKind, fields = "Yaw", []string{r.Yaw}
		case r.Yaw == "" && len(r.Euler) == 3 && r.Quaternion == nil:
			e.RotationKind, fields = "Euler", r.Euler
		case r.Yaw == "" && r.Euler == nil && len(r.Quaternion) == 4:
			e.RotationKind, fields = "Quaternion", r.Quaternion
		default:
			return fmt.Errorf("entity %q: movement_sample.rotation requires one yaw, three Euler or four quaternion fields", e.Name)
		}
	}
	mask, err := movementMask(*e, append(append([]string{}, fields...), spec.State...))
	if err != nil {
		return err
	}
	for _, name := range fields {
		for _, v := range e.TickVars {
			if v.SnakeName != name {
				continue
			}
			if v.ProtoType != "float" && v.ProtoType != "double" {
				return fmt.Errorf("entity %q: rotation field %q must be float or double", e.Name, name)
			}
			e.RotationFields = append(e.RotationFields, v)
			e.RotationMask |= 1 << v.BitIndex
		}
	}
	e.MovementMask = mask
	e.StateMask = mask &^ (e.RotationMask | e.PositionMask)
	return nil
}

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
