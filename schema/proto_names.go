package schema

import "fmt"

// fixedProtoMessages are the envelope and transition messages every generated
// protocol may declare in the same package as schema-derived messages. They are
// claimed even when an envelope is omitted (for example ClientMessage without
// commands) so adding a schema family later cannot introduce a clash.
var fixedProtoMessages = []string{
	"EntityRemoved", "EntityUpdate", "ClientMessage", "ClientPacket", "WorldUpdate",
	"ServerEvent", "SpaceChanged", "SpaceSettled", "WorldCleared", "ServerMessage",
	"ServerTick",
}

// generatedTypeNames are package-level identifiers the generated Go, JS and C#
// code declares next to the protocol types, so a custom type cannot take them.
var generatedTypeNames = []string{
	"Client", "ClientFactory", "CommandBuilders", "CommandErrorHandler", "CommandRouter",
	"ContentSchemaHash", "CreateClient", "Definitions", "EntityManager", "EventBroadcaster",
	"EventManager", "HostOptions", "ISyncedEntity", "InspectorSchema", "LoadDefinitions",
	"MarshalEntityRemoved", "NewCommandRouter", "NewEntityManager", "NewEventBroadcaster",
	"NewEventManager", "NewRuntime", "NewServer", "NewWorldManager", "RestoreEntity", "Runtime",
	"SchemaFingerprint", "Synced", "SyncedEntity", "WorldManager",
}

// validateCustomTypeNames rejects a custom type named like an identifier the
// generated code declares for the protocol: the built-in helpers and, per
// entity and command, the synced wrapper, its constructor and wrapper hook,
// the command builders and send helpers, and per world type its loader.
func validateCustomTypeNames(pd ProtoTemplateData) error {
	taken := make(map[string]string)
	for _, name := range generatedTypeNames {
		taken[name] = "a generated helper"
	}
	for _, entity := range pd.Entities {
		for _, name := range []string{"Synced" + entity.Name, "NewSynced" + entity.Name, "Register" + entity.Name + "Wrapper"} {
			taken[name] = "entity " + entity.Name
		}
	}
	for _, command := range pd.Commands {
		for _, name := range []string{"Build" + command.Name + "Command", "Send" + command.Name, "Send" + command.Name + "Ordered"} {
			taken[name] = "command " + command.Name
		}
	}
	for _, world := range pd.WorldTypes {
		taken["Load"+world.DataName] = "world " + world.Name
	}
	for _, typ := range pd.CustomTypes {
		if source, ok := taken[typ.Name]; ok {
			return fmt.Errorf("custom type %q clashes with a generated name of %s", typ.Name, source)
		}
	}
	return nil
}

// validateProtoMessageNames rejects two generated top-level protobuf messages
// with one name: custom types, <Entity>State/<Entity>Delta, <Command>Command,
// world <Type>Data, <Event>Event and the fixed envelope messages share a
// package, and every client codec emits one type per message.
func validateProtoMessageNames(pd ProtoTemplateData) error {
	claimed := make(map[string]string, len(fixedProtoMessages)+len(pd.CustomTypes)+2*len(pd.Entities)+len(pd.Commands)+len(pd.WorldTypes)+len(pd.Events))
	claim := func(name, source string) error {
		if prev, exists := claimed[name]; exists {
			return fmt.Errorf("generated protocol message %q for %s clashes with %s", name, source, prev)
		}
		claimed[name] = source
		return nil
	}
	for _, name := range fixedProtoMessages {
		if err := claim(name, "the built-in "+name+" message"); err != nil {
			return err
		}
	}
	for _, typ := range pd.CustomTypes {
		if err := claim(typ.Name, "custom type "+typ.Name); err != nil {
			return err
		}
	}
	for _, entity := range pd.Entities {
		for _, name := range []string{entity.Name + "State", entity.Name + "Delta"} {
			if err := claim(name, "entity "+entity.Name); err != nil {
				return err
			}
		}
	}
	for _, command := range pd.Commands {
		if err := claim(command.Name+"Command", "command "+command.Name); err != nil {
			return err
		}
	}
	for _, world := range pd.WorldTypes {
		if err := claim(world.DataName, "world type "+world.Name); err != nil {
			return err
		}
	}
	for _, event := range pd.Events {
		if err := claim(event.Name+"Event", "event "+event.Name); err != nil {
			return err
		}
	}
	return nil
}
