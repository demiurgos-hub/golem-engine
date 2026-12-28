package schema

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeWorkerSchema(t *testing.T, dir, file, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerCommandConfig(t *testing.T) {
	root := t.TempDir()
	for config, want := range map[string]string{
		"{}":                             "schemas/worker_commands/",
		"worker_command_schema: private": "private",
	} {
		writeWorkerSchema(t, root, "golem.yaml", config)
		cfg, err := LoadConfig(root)
		if err != nil || cfg.WorkerCommandSchemas != want {
			t.Fatalf("config %q: %#v, %v", config, cfg, err)
		}
		if commands, err := LoadWorkerCommands(filepath.Join(root, want), nil, nil, nil); err != nil || len(commands) != 0 {
			t.Fatalf("missing optional directory: %v, %v", commands, err)
		}
	}
}

func TestLoadWorkerCommands(t *testing.T) {
	dir := t.TempDir()
	writeWorkerSchema(t, dir, "a.yaml", "worker_command: SpawnPatrol\ntarget: worker\nfields: {x: float, count: {type: int32}}")
	writeWorkerSchema(t, dir, "b.yaml", "worker_command: ApplyDamage\ntarget: entity\nfields: {attacker_id: int64}")
	writeWorkerSchema(t, dir, "c.yaml", "worker_command: RequestTrade\ntarget: entity\nentity_type: Player\nfields: {item: Item}\nreply: {item: Item, accepted: bool, receipt: bytes}")
	writeWorkerSchema(t, dir, "d.yaml", "worker_command: Ping\ntarget: worker\nreply: {}")
	commands, err := LoadWorkerCommands(dir, map[string]CustomTypeData{"Item": {Name: "Item"}}, []EntityData{{Name: "Player"}}, nil)
	if err != nil || len(commands) != 4 {
		t.Fatalf("commands: %v, %v", commands, err)
	}
	if c := commands[0]; c.Target != "worker" || c.RequestName != "" || c.Fields[0].GoType != "int32" || c.Fields[1].GoType != "float32" {
		t.Fatalf("worker command: %+v", c)
	}
	if c := commands[1]; c.Target != "entity" || c.EntityType != "" || c.Fields[0].GoName != "AttackerID" {
		t.Fatalf("entity command: %+v", c)
	}
	if c := commands[2]; c.EntityType != "Player" || c.RequestName != "RequestTrade" || c.Fields[0].Custom.Name != "Item" || c.Reply[1].Custom.Name != "Item" || c.Reply[2].GoType != "[]byte" {
		t.Fatalf("typed command: %+v", c)
	}
	if commands[3].RequestName != "RequestPing" {
		t.Fatal("empty reply must still generate requests")
	}
}

func TestWorkerCommandValidation(t *testing.T) {
	const base = "worker_command: Trade\ntarget: entity\n"
	for _, tc := range []struct{ file, second, want string }{
		{"command: Trade\ntarget: entity", "", "unknown Worker command key"},
		{"target: worker", "", "worker_command"},
		{"worker_command: 1Foo\ntarget: worker", "", "identifier"},
		{"worker_command: private\ntarget: entity", "", "identifier"},
		{"worker_command: A-B\ntarget: entity", "", "identifier"},
		{"worker_command: Trade", "", "target"},
		{"worker_command: Trade\ntarget: session", "", "target"},
		{"worker_command: Trade\ntarget: worker\nentity_type: Player", "", "entity_type"},
		{base + "entity_type: Goblin", "", "unknown entity_type"},
		{base + "entity_type: ''", "", "unknown entity_type"},
		{base + "tag: 1", "", "tag"},
		{base + "fields: {id: {tag: 1, type: int64}}", "", "wire tags"},
		{base + "fields: {bad-key: int32}", "", "field name"},
		{base + "fields: {a_b: int32, aB: float}", "", "Go field AB"},
		{base + "reply: {actor_id: int64, actorID: int64}", "", "Go field ActorID"},
		{base + "fields: {unknown: Object}", "", "unknown type"},
		{base + "reply: {value: list<int64>}", "", "unknown type"},
		{base + "reply: false", "", "mapping"},
		{base + "reply: null", "", "mapping"},
		{base, base, "duplicate command"},
		{"worker_command: Walk\ntarget: entity", "", "player command"},
		{base + "reply: {}", "worker_command: RequestTrade\ntarget: worker\nreply: {}", "method RequestTrade"},
		{base + "reply: {}", "worker_command: TradeFrom\ntarget: entity\nreply: {}", "method RequestTradeFrom"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			dir := t.TempDir()
			writeWorkerSchema(t, dir, "a.yaml", tc.file)
			if tc.second != "" {
				writeWorkerSchema(t, dir, "b.yaml", tc.second)
			}
			_, err := LoadWorkerCommands(dir, nil, []EntityData{{Name: "Player"}}, []CommandData{{Name: "Walk"}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestWorkerCommandInPlayerDirectory(t *testing.T) {
	for _, body := range []string{
		"worker_command: Damage\ntarget: entity",
		"command: Walk\nworker_command: Damage\ntarget: entity",
		"command: Walk\ntarget: worker",
		"command: Walk\nreply: {}",
	} {
		dir := t.TempDir()
		writeWorkerSchema(t, dir, "bad.yaml", body)
		if _, err := LoadCommands(dir, nil); err == nil || !strings.Contains(err.Error(), "worker_command_schema") {
			t.Fatalf("%s: %v", body, err)
		}
	}
}
