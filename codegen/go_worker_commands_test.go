package codegen

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const workerProject = `proto:
  package: game
  out: out/entities.proto
integrations:
  go-server: {out: out/server, package: generated}
`

func workerProjectInputs(t *testing.T, dir, config string) {
	t.Helper()
	writeConsumerFile(t, dir, "golem.yaml", config)
	writeConsumerFile(t, dir, "schemas/entities/player.yaml", "entity: Player\nvars: {}\n")
	writeConsumerFile(t, dir, "schemas/types/leaf.yaml", `type: Leaf
fields:
  raw: {type: bytes, tag: 1}
  chunks: {type: list<bytes>, tag: 2}
  scores: {type: list<int64>, tag: 3}
`)
	writeConsumerFile(t, dir, "schemas/types/bag.yaml", `type: Bag
fields:
  sample: {type: Leaf, tag: 1}
  items: {type: list<Leaf>, tag: 2}
`)
}

func workerOneWayInputs(t *testing.T, dir string) {
	t.Helper()
	writeConsumerFile(t, dir, "schemas/worker_commands/damage.yaml", `worker_command: ApplyDamage
target: entity
fields: {attacker_id: int64, amount: int32, bag: Bag, raw: bytes, from: int32}
`)
	writeConsumerFile(t, dir, "schemas/worker_commands/destination.yaml", `worker_command: SetDestination
target: entity
entity_type: Player
fields: {x: float, y: float}
`)
	writeConsumerFile(t, dir, "schemas/worker_commands/patrol.yaml", `worker_command: SpawnPatrol
target: worker
fields: {count: int32}
`)
}

func workerReplyInputs(t *testing.T, dir string) {
	t.Helper()
	writeConsumerFile(t, dir, "schemas/worker_commands/trade.yaml", `worker_command: RequestTrade
target: entity
entity_type: Player
fields: {requester_id: int64, bag: Bag, raw: bytes}
reply: {accepted: bool, bag: Bag, receipt: bytes}
`)
	writeConsumerFile(t, dir, "schemas/worker_commands/ping.yaml", "worker_command: Ping\ntarget: worker\nreply: {}\n")
	writeConsumerFile(t, dir, "schemas/worker_commands/lookup.yaml", "worker_command: Lookup\ntarget: entity\nreply: {value: string}\n")
}

func TestBakeWorkerCommandNames(t *testing.T) {
	for _, tc := range []struct{ cmd, path, body, want string }{
		{"Trade", "schemas/types/type.yaml", "type: WorkerCommandRouter", "WorkerCommandRouter"},
		{"Trade", "schemas/types/type.yaml", "type: TradeWorkerCommand", "TradeWorkerCommand"},
		{"Trade", "schemas/types/type.yaml", "type: TradeWorkerReply", "TradeWorkerReply"},
		{"Trade", "schemas/commands/trade.yaml", "command: TradeWorker", "TradeWorkerCommand"},
		{"ClientMessage_Trade", "schemas/commands/trade.yaml", "command: TradeWorker", "ClientMessage_TradeWorkerCommand"},
		{"SyncedTrade", "schemas/entities/other.yaml", "entity: TradeWorkerCommand", "SyncedTradeWorkerCommand"},
		{"NewSyncedTrade", "schemas/entities/other.yaml", "entity: TradeWorkerReply", "NewSyncedTradeWorkerReply"},
		{"Trade", "constants.yaml", "sets:\n  trade: {worker_reply: yes_reply}", "TradeWorkerReply"},
		{"ContentTrade", "schema.json", `{"version":1,"types":[{"name":"TradeWorkerReply","kind":"record","fields":[{"name":"label","type":"string"}]}]}`, "ContentTradeWorkerReply"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			dir := t.TempDir()
			config := workerProject + "worker_command_schema: private\n"
			switch tc.path {
			case "constants.yaml":
				config += "protocol_constants: constants.yaml\n"
			case "schema.json":
				config += "content: {schema: schema.json, bundle: bundle.json}\n"
				writeConsumerFile(t, dir, "bundle.json", `{"version":1,"definitions":[]}`)
			}
			workerProjectInputs(t, dir, config)
			writeConsumerFile(t, dir, tc.path, tc.body)
			writeConsumerFile(t, dir, "private/cmd.yaml", "worker_command: "+tc.cmd+"\ntarget: entity\nreply: {}")
			if err := Bake(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want conflict on %s, got %v", tc.want, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "out")); !os.IsNotExist(err) {
				t.Fatalf("unexpected output before validation: %v", err)
			}
		})
	}
}

func TestBakeWorkerCommandIsolation(t *testing.T) {
	checkWorkerIsolation(t, t.TempDir(), `  go-client: {out: out/client}
  csharp-client: {out: out/csharp}
  unity: {out: out/csharp}
  ebiten: {out: out/ebiten, protocol_import: example.com/game/client}
`)
}

func TestBakeWorkerCommandJSIsolation(t *testing.T) {
	checkWorkerIsolation(t, prepareJSBakeProject(t), `  js-client: {out: out/js}
  phaser: {out: out/phaser, protocol_import: ../js/}
  threlte: {out: out/threlte, protocol_import: ../js/}
`)
}

func checkWorkerIsolation(t *testing.T, dir, clients string) {
	t.Helper()
	workerProjectInputs(t, dir, workerProject+clients)
	writeConsumerFile(t, dir, "schemas/commands/walk.yaml", "command: Walk\nfields: {speed: float}\n")
	writeConsumerFile(t, dir, "schemas/events/hit.yaml", "event: Hit\ntarget: session\nfields: {amount: int32}\n")
	var baseline map[string]string
	for _, enabled := range []bool{false, true} {
		if enabled {
			workerOneWayInputs(t, dir)
			workerReplyInputs(t, dir)
			result, err := checkUnchanged(t, dir)
			if err != nil || len(result.Drift) != 1 || result.Drift[0] != (Drift{Kind: DriftStale, Path: "out/server/golem_helpers.go"}) {
				t.Fatalf("expected only stale Go server helpers: %+v, %v", result, err)
			}
		}
		if err := Bake(dir); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "out")
		hashes := treeHash(t, out)
		delete(hashes, filepath.Join("server", "golem_helpers.go"))
		data, err := os.ReadFile(filepath.Join(out, "server", "golem_helpers.go"))
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		for _, line := range strings.Split(src, "\n") {
			if strings.HasPrefix(line, "const SchemaFingerprint = ") {
				hashes["fingerprint"] = line
			}
		}
		if hashes["fingerprint"] == "" || strings.Contains(src, "WorkerCommandRouter") != enabled {
			t.Fatal("missing fingerprint or unexpected Worker router")
		}
		if !enabled {
			baseline = hashes
			continue
		}
		if !maps.Equal(baseline, hashes) {
			t.Fatalf("Worker schema changed public output: before %v, after %v", baseline, hashes)
		}
		for _, want := range []string{
			"SendRequestTrade(entityID int64, cmd RequestTradeWorkerCommand)",
			"OnRequestTrade(fn func(from golem.WorkerID, target *SyncedPlayer, cmd RequestTradeWorkerCommand) (RequestTradeWorkerReply, error))",
			"RequestTrade(ctx context.Context, entityID int64, cmd RequestTradeWorkerCommand, done func(RequestTradeWorkerReply, error))",
			"RequestTradeFrom(ctx context.Context, sourceID int64, entityID int64, cmd RequestTradeWorkerCommand, done func(*golem.Worker, golem.Entity, RequestTradeWorkerReply, error))",
			"golem.RequestWorkerCommand[RequestTradeWorkerReply](ctx, r.worker, golem.WorkerEntityTarget(entityID), cmd.golemClone(), done)",
			"golem.RequestWorkerCommandFrom[PingWorkerReply](ctx, r.worker, sourceID, golem.WorkerTarget(workerID), cmd.golemClone(), done)",
			"OnLookup(fn func(from golem.WorkerID, target golem.Entity, cmd LookupWorkerCommand) (LookupWorkerReply, error))",
			"return reply.golemClone(), err",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("missing %s", want)
			}
		}
		for _, unexpected := range []string{"RequestRequestTrade", "RequestApplyDamage", "SpawnPatrolWorkerReply"} {
			if strings.Contains(src, unexpected) {
				t.Errorf("unexpected %s", unexpected)
			}
		}
	}
	if result, err := checkUnchanged(t, dir); err != nil || !result.UpToDate() {
		t.Fatalf("check: %+v, %v", result, err)
	}
}
