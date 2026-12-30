package schema

import (
	"fmt"
	"go/ast"
	"strings"

	"gopkg.in/yaml.v3"
)

// WorkerCommandData describes a server-only Go command. RequestName is empty
// for one-way commands, including when both payloads would have no fields.
type WorkerCommandData struct {
	Name, Target, EntityType string
	Fields, Reply            []WorkerCommandField
	RequestName              string
}

// WorkerCommandField is an in-memory field with no protocol tag.
type WorkerCommandField struct {
	GoName string
	GoType string
	Custom *CustomTypeData
}

// LoadWorkerCommands resolves the optional Worker command directory against
// the project's custom types, entities and player command names.
func LoadWorkerCommands(dir string, customTypes map[string]CustomTypeData, entities []EntityData, players []CommandData) ([]WorkerCommandData, error) {
	entityNames := make(map[string]bool, len(entities))
	for _, e := range entities {
		entityNames[e.Name] = true
	}
	names := make(map[string]string)
	for _, p := range players {
		names[p.Name] = "player command " + p.Name
	}
	requests := make(map[string]string)
	var commands []WorkerCommandData
	_, err := visitYAMLDirectory[map[string]yaml.Node](dir, "Worker commands", true, func(filename string, file map[string]yaml.Node) error {
		for _, key := range SortedKeys(file) {
			switch key {
			case "worker_command", "target", "entity_type", "fields", "reply":
			default:
				return fmt.Errorf("%s: unknown Worker command key %q", filename, key)
			}
		}

		c := WorkerCommandData{Name: file["worker_command"].Value, Target: file["target"].Value}
		if !protoIdentifier(c.Name) || !ast.IsExported(c.Name) {
			return fmt.Errorf("%s: worker_command %q must be an exported Go identifier", filename, c.Name)
		}
		if prev, ok := names[c.Name]; ok {
			return fmt.Errorf("duplicate command name %q in %s and %s", c.Name, prev, filename)
		}
		names[c.Name] = filename
		if c.Target != "entity" && c.Target != "worker" {
			return fmt.Errorf("%s: Worker command %q target must be entity or worker", filename, c.Name)
		}
		if typ, ok := file["entity_type"]; ok {
			if c.Target != "entity" {
				return fmt.Errorf("%s: Worker command %q: entity_type requires target entity", filename, c.Name)
			}
			if !entityNames[typ.Value] {
				return fmt.Errorf("%s: Worker command %q references unknown entity_type %q", filename, c.Name, typ.Value)
			}
			c.EntityType = typ.Value
		}

		var err error
		if fields, ok := file["fields"]; ok {
			c.Fields, err = workerCommandFields(fields, customTypes)
			if err != nil {
				return fmt.Errorf("%s: Worker command %q fields: %w", filename, c.Name, err)
			}
		}
		if reply, ok := file["reply"]; ok {
			c.Reply, err = workerCommandFields(reply, customTypes)
			if err != nil {
				return fmt.Errorf("%s: Worker command %q reply: %w", filename, c.Name, err)
			}
			c.RequestName = "Request" + strings.TrimPrefix(c.Name, "Request")
			for _, method := range []string{c.RequestName, c.RequestName + "From"} {
				if prev, ok := requests[method]; ok {
					return fmt.Errorf("%s: Worker commands %q and %q both generate method %s", filename, prev, c.Name, method)
				}
				requests[method] = c.Name
			}
		}
		commands = append(commands, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return commands, nil
}

func workerCommandFields(node yaml.Node, customTypes map[string]CustomTypeData) ([]WorkerCommandField, error) {
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected a mapping of field names to types")
	}
	var fields map[string]yaml.Node
	if err := node.Decode(&fields); err != nil {
		return nil, err
	}
	var result []WorkerCommandField
	seen := make(map[string]string)
	for _, key := range SortedKeys(fields) {
		// Worker payloads follow the runtime's Go spelling for ID fields
		// (attacker_id -> AttackerID) without renaming any wire fields.
		name := SnakeToPascal(key)
		if key == "id" || strings.HasSuffix(key, "_id") {
			name = strings.TrimSuffix(name, "Id") + "ID"
		}
		if !protoIdentifier(key) || !ast.IsExported(name) {
			return nil, fmt.Errorf("invalid Go field name %q", key)
		}
		if prev, ok := seen[name]; ok {
			return nil, fmt.Errorf("fields %q and %q both generate Go field %s", prev, key, name)
		}
		seen[name] = key

		def := fields[key]
		if def.Kind == yaml.MappingNode && len(def.Content) == 2 && def.Content[0].Value == "type" {
			def = *def.Content[1]
		}
		if def.Kind != yaml.ScalarNode || def.Tag != "!!str" {
			return nil, fmt.Errorf("field %q: expected a type name or {type: name} without wire tags", key)
		}
		field := WorkerCommandField{GoName: name}
		if scalar, ok := LookupScalar(def.Value); ok {
			field.GoType = scalar.GoType
		} else if ct, ok := customTypes[def.Value]; ok {
			field.GoType, field.Custom = ct.Name, &ct
		} else {
			return nil, fmt.Errorf("unknown type %q for field %q (expected a scalar or custom type)", def.Value, key)
		}
		result = append(result, field)
	}
	return result, nil
}
