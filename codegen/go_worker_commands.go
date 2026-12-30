package codegen

import (
	"fmt"
	"strings"

	"github.com/demiurgos-hub/golem-engine/schema"
)

// Server-only declarations share a Go package with protocol types, wrappers,
// constructors and constants. Keep their names out of protocol resolution.
func goServerNames(proto schema.ProtoTemplateData, constants []schema.ProtocolConstantSetData) map[string]string {
	names := make(map[string]string)
	for _, typ := range proto.CustomTypes {
		names[typ.Name] = "protocol custom type " + typ.Name
	}
	for _, entity := range proto.Entities {
		for _, name := range []string{"Synced" + entity.Name, "NewSynced" + entity.Name, entity.Name + "State", entity.Name + "Delta"} {
			names[name] = "replicated entity " + entity.Name
		}
	}
	for _, world := range proto.WorldTypes {
		names[world.DataName] = "replicated world type " + world.Name
	}
	for _, command := range proto.Commands {
		name := commandPayload(command).Name
		names[name] = "command " + command.Name
		names["ClientMessage_"+name] = "command " + command.Name
	}
	for _, event := range proto.Events {
		names[eventPayload(event).Name] = "event " + event.Name
	}
	for _, set := range constants {
		for _, member := range set.Members {
			names[set.Name+member.Name] = "protocol constant " + set.SnakeName + "." + member.SnakeName
		}
	}
	return names
}

func claimWorkerCommandNames(names map[string]string, commands []schema.WorkerCommandData) error {
	if len(commands) == 0 {
		return nil
	}
	claim := func(name, source string) error {
		if prev, exists := names[name]; exists {
			return fmt.Errorf("%s generates Go name %q already used by %s", source, name, prev)
		}
		names[name] = source
		return nil
	}
	if err := claim("WorkerCommandRouter", "Worker command router"); err != nil {
		return err
	}
	for _, c := range commands {
		if err := claim(c.Name+"WorkerCommand", "Worker command "+c.Name); err != nil {
			return err
		}
		if c.RequestName != "" {
			if err := claim(c.Name+"WorkerReply", "Worker reply "+c.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// Reuse the snapshot deep-copy code without changing the shared codec output.
// Skip helpers and methods already present in entities_pb.go.
func goWorkerCloneHelpers(sd schema.SharedData) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, typ := range schema.SnapshotReuseCloneTypes(sd.Entities) {
		seen[typ.Name] = true
	}
	var visit func(*schema.CustomTypeData)
	visit = func(typ *schema.CustomTypeData) {
		if typ == nil || seen[typ.Name] {
			return
		}
		seen[typ.Name] = true
		writeGoCustomTypeClone(&b, *typ)
		for _, field := range typ.Fields {
			visit(field.Custom)
			if field.Collection != nil {
				visit(field.Collection.CustomType)
			}
		}
	}
	helpers := schema.NeedsCloneHelpers(sd.Entities)
	for _, cmd := range sd.WorkerCommands {
		for _, fields := range [][]schema.WorkerCommandField{cmd.Fields, cmd.Reply} {
			for _, field := range fields {
				if !helpers && (field.Custom != nil || field.GoType == "[]byte") {
					writeGoCloneHelpers(&b)
					helpers = true
				}
				visit(field.Custom)
			}
		}
	}
	return b.String()
}
