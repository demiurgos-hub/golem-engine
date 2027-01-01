package codegen

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/demiurgos-hub/golem-engine/schema"
)

func writeConsumerFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func runConsumer(t *testing.T, dir, tool string, args ...string) {
	t.Helper()
	path, err := exec.LookPath(tool)
	if err != nil {
		if os.Getenv("GOLEM_REQUIRE_CONSUMERS") == "1" {
			t.Fatal(err)
		}
		t.Skipf("%s required for generated consumer", tool)
	}
	cmd := exec.Command(path, args...)
	cmd.Dir = dir
	for _, pair := range os.Environ() {
		if !strings.HasPrefix(pair, "GOWORK=") {
			cmd.Env = append(cmd.Env, pair)
		}
	}
	cmd.Env = append(cmd.Env, "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", tool, args, err, out)
	}
}

func renderConsumerTemplate(t *testing.T, dir, templateName, output string, data any) {
	t.Helper()
	tmpl, err := loadEmbeddedTemplate("templates/" + templateName)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := tmpl.Execute(&b, data); err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, output, b.String())
}

func TestResolutionGeneratedGoConsumers(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeConsumerFile(t, dir, "go.mod", fmt.Sprintf(`module resolutionconsumer
go 1.25.4
require github.com/demiurgos-hub/golem-engine v0.0.0
replace github.com/demiurgos-hub/golem-engine => %q
replace github.com/demiurgos-hub/golem-engine/golem/collision => %q
replace github.com/demiurgos-hub/golem-engine/golem/nav => %q
replace github.com/demiurgos-hub/golem-engine/golem/physics3d => %q
`, filepath.ToSlash(root), filepath.ToSlash(filepath.Join(root, "golem/collision")), filepath.ToSlash(filepath.Join(root, "golem/nav")), filepath.ToSlash(filepath.Join(root, "golem/physics3d"))))
	for _, target := range []string{"server", "client"} {
		pd := resolutionFixture(2)
		pd.Entities[0].MovementMask = 3
		pd.Entities[0].PositionMask = 3
		pd.Entities[0].MovementReplicationRate = 20
		pd.Layout.Entity.Movement = true
		types := map[string]schema.CustomTypeData{"Item": pd.CustomTypes[0]}
		worlds := append(pd.WorldTypes,
			schema.BuildWorldTypeData(schema.WorldSchemaFile{World: "TiledMap", Source: &schema.WorldSourceDef{Format: "tiled", Extract: []schema.WorldExtractDef{{Name: "speed", Type: "float"}}}}, types),
			schema.BuildWorldTypeData(schema.WorldSchemaFile{World: "LDtkMap", Source: &schema.WorldSourceDef{Format: "ldtk", URLPrefix: "/maps/", Extract: []schema.WorldExtractDef{{Name: "limit", Type: "int64"}}}}, types),
			schema.BuildWorldTypeData(schema.WorldSchemaFile{World: "ItemList", Source: &schema.WorldSourceDef{Format: "catalog", Type: "Item"}}, types),
		)
		// Badge's var "id" shares its name with no generated member; NewSyncedBadge
		// must still compile with it as a parameter.
		entities := append(pd.Entities, schema.BuildEntityData(schema.SchemaFile{Entity: "Badge", Vars: map[string]schema.SchemaVarDef{"id": {Type: "int32", Tag: 1}}}, 2, types))
		// A var named bytes must not shadow the bytes package the setters use.
		entities = append(entities, schema.BuildEntityData(schema.SchemaFile{Entity: "Blobby", SnapshotReuse: true, Vars: map[string]schema.SchemaVarDef{"bytes": {Type: "bytes", Tag: 1}}}, 2, types))
		// Bytes vars named like the private bytes helpers must not clash with
		// them. An explicit tag keeps its envelope tags clear of Beacon's.
		sharerTag := 20
		entities = append(entities, schema.BuildEntityData(schema.SchemaFile{Entity: "Sharer", Tag: &sharerTag, Vars: map[string]schema.SchemaVarDef{"full_state_shared": {Type: "bytes", Tag: 1}, "flush_delta_shared": {Type: "bytes", Tag: 2}}}, 2, types))
		entities = append(entities, snapshotReuseListEntities(pd.CustomTypes)...)
		pd = schema.BuildProtoData(&schema.Config{Simulation: schema.SimulationConfig{Dimensions: 2}}, entities, pd.Commands, worlds, pd.CustomTypes, pd.Events)
		out := filepath.Join(dir, target)
		imp := "github.com/demiurgos-hub/golem-engine/golem"
		if target == "client" {
			imp += "-go-client"
		}
		if err := generateGoProto(out, imp, "generated", pd.Entities, pd.Commands, pd.WorldTypes, pd.Events, pd); err != nil {
			t.Fatal(err)
		}
		if target == "server" {
			if err := generateGoInspectorSchema(out, imp, "generated", pd.Entities, pd); err != nil {
				t.Fatal(err)
			}
			fixtures := filepath.ToSlash(filepath.Join(root, "golem-inspector/src/protocol/testdata"))
			writeConsumerFile(t, out, "inspector_fixture_test.go", strings.ReplaceAll(goInspectorFixtureContract, "FIXTURE_DIR", fixtures))
		}
		for _, entity := range pd.Entities {
			entity.GoPackage, entity.GolemImport = "generated", imp
			name := "go_server/server.go.tmpl"
			if target == "client" {
				name = "go_client/client.go.tmpl"
			}
			renderConsumerTemplate(t, out, name, strings.ToLower(entity.Name)+"_synced.go", entity)
		}
		writeConsumerFile(t, out, "codec_test.go", goCodecContract)
		writeConsumerFile(t, out, "world_test.go", goWorldContract)
		if target == "client" {
			renderConsumerTemplate(t, out, "go_client/manager.go.tmpl", "manager.go", schema.SharedData{GoPackage: "generated", GolemImport: imp, Entities: pd.Entities})
			writeConsumerFile(t, out, "client_test.go", goClientContract)
			writeConsumerFile(t, out, "manager_test.go", goManagerContract)
			writeConsumerFile(t, out, "owner_revision_test.go", goOwnerRevisionContract)
			writeConsumerFile(t, out, "custom_var_test.go", goCustomVarClientContract)
			renderConsumerTemplate(t, out, "go_client/world_manager.go.tmpl", "world_manager.go", schema.SharedData{GoPackage: "generated", WorldTypes: pd.WorldTypes})
			writeConsumerFile(t, out, "world_manager_test.go", goWorldManagerContract)
		} else {
			writeConsumerFile(t, out, "state_test.go", goFullStateContract)
			writeConsumerFile(t, out, "badge_test.go", goBadgeContract)
			writeConsumerFile(t, out, "snapshot_reuse_test.go", goSnapshotReuseContract)
			writeConsumerFile(t, out, "custom_var_test.go", goCustomVarServerContract)
			writeConsumerFile(t, out, "snapshot_reuse_lists_test.go", goSnapshotReuseListsContract)
			writeConsumerFile(t, out, "dirty_handle_test.go", goDirtyHandleContract)
			writeConsumerFile(t, out, "bytes_test.go", strings.ReplaceAll(goBytesContract, "ACTOR_NEW_ARGS", actorConstructorArgs(pd.Entities[0])))
		}
	}
	// Keep the fixed-scalar fixture separate from the inspector wire schema.
	out := filepath.Join(dir, "scalar")
	const imp = "github.com/demiurgos-hub/golem-engine/golem"
	tag := 40
	counter := schema.BuildEntityData(schema.SchemaFile{Entity: "Counter", Tag: &tag, MovementSample: &schema.MovementSpec{State: []string{"score"}}, Vars: map[string]schema.SchemaVarDef{
		"score": {Type: "sint32", Tag: 1}, "balance": {Type: "int64", Tag: 16, Visibility: "owner"},
	}}, 2, nil)
	pd := schema.BuildProtoData(&schema.Config{Simulation: schema.SimulationConfig{Dimensions: 2}}, []schema.EntityData{counter}, nil, nil, nil, nil)
	if err := generateGoProto(out, imp, "generated", pd.Entities, nil, nil, nil, pd); err != nil {
		t.Fatal(err)
	}
	counter = pd.Entities[0]
	counter.GoPackage, counter.GolemImport = "generated", imp
	renderConsumerTemplate(t, out, "go_server/server.go.tmpl", "counter_synced.go", counter)
	writeConsumerFile(t, out, "scalar_test.go", goScalarFlushContract)
	writeConsumerFile(t, out, "movement_test.go", `package generated

import (
 "context"
 "testing"
 "time"
 "github.com/demiurgos-hub/golem-engine/golem"
 "github.com/demiurgos-hub/golem-engine/golem/registry"
)

func TestMovement(t *testing.T) {
 srv:=golem.NewServer(golem.ServerConfig{TickRate:60,SendMovementSamples:true})
 ctx,cancel:=context.WithTimeout(context.Background(),3*time.Second)
 defer cancel()
 c:=NewSyncedCounter(0,0,0,0,17)
 c.BindServer(srv)
 var sample uint64
 check:=func(raw []byte, tick,mask uint64){
  var m EntityUpdate
  if err:=m.Unmarshal(raw);err!=nil || m.MovementTick!=tick || m.MovementMask!=mask {t.Fatalf("%v: %+v wanted %d/%d",err,m,tick,mask)}
 }
 srv.OnTick(func(_ float64,s *golem.Server){
  if sample==0 {
   c.SetPosition(1,0)
   c.SetScore(2)
   sample=s.WireTick()
   data,_:=c.FlushUpdate()
   check(data,sample,1|counterFieldScore)
   return
  }
  c.SetBalance(3)
  data,_:=c.FlushUpdate()
  check(data,0,0)
  retry,_:=c.MarshalDeltaMask(counterFieldScore)
  check(retry,sample,counterFieldScore)
  full,_:=registry.ReplicationFull(c,true)
  check(full,sample,0)
  check(c.Golem_AppendFullUpdate(nil,false),sample,0)
  persisted,_:=c.FullUpdate()
  check(persisted,0,0)
  cancel()
 })
 if err:=srv.Run(ctx);err!=context.Canceled || sample==0 {t.Fatal(err)}
}
`)
	runConsumer(t, dir, "go", "mod", "tidy")
	args := []string{"test", "-count=1", "./..."}
	if os.Getenv("GOLEM_CONSUMER_RACE") == "1" {
		args = append(args, "-race")
	}
	runConsumer(t, dir, "go", args...)
	if os.Getenv("GOLEM_CONSUMER_BENCH") == "1" {
		// Prints the snapshot capture benchmarks of the game's shape.
		cmd := exec.Command("go", "test", "-run", "^$", "-bench", "Capture", "-benchmem", "-count", "3", "./server")
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "GOWORK=off")
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatal(err)
		}
	}
}

// snapshotReuseListEntities are the opted-in entities with list, dict and
// custom vars the server contracts exercise: Terrain holds every shape the
// copying covers, Chunk and ChunkPlain have the game's terrain shape (four
// 256-byte bytes, four lists of a three-field type) with and without
// snapshot_reuse. Explicit tags keep their envelope tags clear of the rest.
func snapshotReuseListEntities(customTypes []schema.CustomTypeData) []schema.EntityData {
	types := map[string]schema.CustomTypeData{}
	for _, ct := range customTypes {
		types[ct.Name] = ct
	}
	terrainTag, chunkTag, plainTag := 30, 32, 34
	terrain := schema.BuildEntityData(schema.SchemaFile{Entity: "Terrain", Tag: &terrainTag, SnapshotReuse: true, Vars: map[string]schema.SchemaVarDef{
		"blob": {Type: "bytes", Tag: 1}, "harvest": {Type: "list<Item>", Tag: 2}, "counts": {Type: "list<int32>", Tag: 3},
		"named": {Type: "dict<string, Recipe>", Tag: 4}, "plan": {Type: "Recipe", Tag: 5}, "chunks": {Type: "list<bytes>", Tag: 6},
		"seed": {Type: "list<Stack>", Tag: 7, Sync: "once"},
	}}, 2, types)
	chunkVars := map[string]schema.SchemaVarDef{}
	for i := 1; i <= 4; i++ {
		chunkVars[fmt.Sprintf("layer%d", i)] = schema.SchemaVarDef{Type: "bytes", Tag: i}
		chunkVars[fmt.Sprintf("nodes%d", i)] = schema.SchemaVarDef{Type: "list<Item>", Tag: 4 + i}
	}
	chunk := schema.BuildEntityData(schema.SchemaFile{Entity: "Chunk", Tag: &chunkTag, SnapshotReuse: true, Vars: chunkVars}, 2, types)
	plain := schema.BuildEntityData(schema.SchemaFile{Entity: "ChunkPlain", Tag: &plainTag, Vars: chunkVars}, 2, types)
	return []schema.EntityData{terrain, chunk, plain}
}

// actorConstructorArgs passes seed for the Actor's seed var and a zero value
// for every other var, in constructor order.
func actorConstructorArgs(actor schema.EntityData) string {
	var b strings.Builder
	for _, v := range actor.AllVars {
		if v.SnakeName == "seed" {
			b.WriteString(", seed")
		} else {
			b.WriteString(", *new(" + v.GoType + ")")
		}
	}
	return b.String()
}

const goBadgeContract = `package generated

import (
	"bytes"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem"
	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func TestVarNamedBytes(t *testing.T) {
	in := []byte{1, 2}
	b := NewSyncedBlobby(0, 0, in)
	in[0] = 9
	b.SetBytes([]byte{3})
	if got := b.Bytes(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("Bytes() = %v", got)
	}
}

// Public state methods hand out and take copies of bytes, so writing through
// them cannot change the entity behind its revision or an earlier delta.
func TestBytesOwnership(t *testing.T) {
	st := &BlobbyState{EntityId: 3, Bytes: []byte{1}}
	b := &SyncedBlobby{}
	b.ApplyState(st)
	st.Bytes[0] = 9
	if b.Bytes()[0] != 1 {
		t.Fatal("ApplyState kept the caller's slice")
	}
	b.SetBytes([]byte{2})
	d := b.FlushDelta()
	full := b.FullState()
	full.Bytes[0] = 7
	if b.Bytes()[0] != 2 || (*d.Bytes)[0] != 2 {
		t.Fatalf("FullState shared bytes with the entity or the delta: %v %v", b.Bytes(), *d.Bytes)
	}
	(*d.Bytes)[0] = 8
	if b.Bytes()[0] != 2 {
		t.Fatal("FlushDelta shared bytes with the entity")
	}

	// A cached capture equals a full one after writes through those copies.
	srv := golem.NewServer(golem.ServerConfig{ReuseSnapshotRecords: true})
	c := NewSyncedBlobby(0, 0, []byte{5}, 11)
	if err := srv.CreateEntity(c); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.CaptureSnapshot("fp"); err != nil {
		t.Fatal(err)
	}
	c.FullState().Bytes[0] = 6
	cached, err := srv.CaptureSnapshot("fp")
	if err != nil {
		t.Fatal(err)
	}
	full2, err := snapshot.CaptureSpaced([]registry.SpacedEntity{{Entity: c}}, "fp")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := snapshot.Decode(cached, "fp")
	z, _ := snapshot.Decode(full2, "fp")
	if len(a) != 1 || len(z) != 1 || !bytes.Equal(a[0].StateData, z[0].StateData) {
		t.Fatal("cached capture differs from a full capture after a write through FullState")
	}
}

func TestVarNamedIDConstructor(t *testing.T) {
	b := NewSyncedBadge(1, 2, 7, 42)
	if b.EntityID() != 42 || b.Id() != 7 {
		t.Fatalf("NewSyncedBadge: entity %d id %d", b.EntityID(), b.Id())
	}
	if NewSyncedBadge(1, 2, 7).EntityID() != 0 {
		t.Fatal("NewSyncedBadge without entity ID")
	}
}
`

func TestResolutionGeneratedJSConsumer(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	tsc := filepath.Join(root, "golem-js/node_modules/typescript/lib/tsc.js")
	if _, err := os.Stat(tsc); err != nil {
		if os.Getenv("GOLEM_REQUIRE_CONSUMERS") == "1" {
			t.Fatal(err)
		}
		t.Skip("install golem-js dependencies to check generated TypeScript")
	}
	dir := t.TempDir()
	pd := resolutionFixture(2)
	pd.Entities[0].MovementMask = 3
	pd.Entities[0].PositionMask = 3
	pd.Entities[0].MovementReplicationRate = 20
	pd.Layout.Entity.Movement = true
	for i, binding := range []*schema.RotationSpec{{Yaw: "ry"}, {Euler: []string{"rx", "ry", "rz"}}, {Quaternion: []string{"rx", "ry", "rz", "rw"}}} {
		tag := 990 + i*2
		pd.Entities = append(pd.Entities, schema.BuildEntityData(schema.SchemaFile{
			Entity: []string{"Heading", "Angles", "Orientation"}[i], Tag: &tag,
			MovementSample: &schema.MovementSpec{Rotation: binding, State: []string{"moving"}},
			Vars: map[string]schema.SchemaVarDef{
				"rx": {Type: "float", Tag: 1}, "ry": {Type: "float", Tag: 2}, "rz": {Type: "float", Tag: 3}, "rw": {Type: "float", Tag: 4}, "moving": {Type: "bool", Tag: 5},
			},
		}, 2, nil))
	}
	pd.Events = append(pd.Events,
		schema.BuildEventData(schema.EventSchemaFile{Event: "Pulse", Target: "entity", EntityType: "Beacon"}, nil),
		schema.BuildEventData(schema.EventSchemaFile{Event: "Private", Target: "session"}, nil))
	pd = schema.BuildProtoData(&schema.Config{Simulation: schema.SimulationConfig{Dimensions: 2}}, pd.Entities, pd.Commands, pd.WorldTypes, pd.CustomTypes, pd.Events)

	module := filepath.Join(dir, "node_modules/golem-engine")
	if err := os.CopyFS(module, os.DirFS(filepath.Join(root, "golem-js/dist"))); err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, module, "package.json", `{"name":"golem-engine","type":"module","exports":{"types":"./index.d.ts","import":"./index.js"}}`)
	writeConsumerFile(t, dir, "package.json", `{"type":"module"}`)
	if err := generateJSProto(dir, "golem-engine", pd.Entities, pd.Commands, pd.WorldTypes, pd.Events, pd); err != nil {
		t.Fatal(err)
	}
	for _, entity := range pd.Entities {
		renderConsumerTemplate(t, dir, "js/client.ts.tmpl", entity.Name+"Synced.ts", entity)
	}
	writeConsumerFile(t, dir, "tsconfig.json", `{"compilerOptions":{"target":"ES2022","module":"NodeNext","moduleResolution":"NodeNext","strict":true,"skipLibCheck":true,"outDir":"out"},"include":["*.ts"]}`)
	renderConsumerTemplate(t, dir, "js/manager.ts.tmpl", "EntityManager.ts", schema.SharedData{GolemImport: "golem-engine", Entities: pd.Entities})
	renderConsumerTemplate(t, dir, "js/event_manager.ts.tmpl", "EventManager.ts", schema.SharedData{GolemImport: "golem-engine", Entities: pd.Entities, Events: pd.Events})
	writeConsumerFile(t, dir, "events.mjs", jsEventManagerContract)
	renderConsumerTemplate(t, dir, "js/world_manager.ts.tmpl", "WorldManager.ts", schema.SharedData{WorldTypes: pd.WorldTypes, WorldCatalogCustomTypes: schema.WorldCatalogCustomTypeNames(pd.WorldTypes)})
	writeConsumerFile(t, dir, "world_check.ts", jsWorldManagerCheck)
	writeConsumerFile(t, dir, "world.mjs", jsWorldManagerContract)

	writeConsumerFile(t, dir, "manager.mjs", jsManagerContract)
	writeConsumerFile(t, dir, "contract.mjs", jsCodecContract)
	writeConsumerFile(t, dir, "custom_var.mjs", jsCustomVarContract)
	runConsumer(t, dir, "node", tsc, "-p", "tsconfig.json")
	runConsumer(t, dir, "node", "contract.mjs")
	runConsumer(t, dir, "node", "custom_var.mjs")
	runConsumer(t, dir, "node", "manager.mjs")
	runConsumer(t, dir, "node", "events.mjs")
	runConsumer(t, dir, "node", "world.mjs")
}

func TestResolutionGeneratedCSharpConsumer(t *testing.T) {
	if _, err := exec.LookPath("dotnet"); err != nil {
		if os.Getenv("GOLEM_REQUIRE_CONSUMERS") == "1" {
			t.Fatal(err)
		}
		t.Skip(".NET SDK required for C# codec checks")
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pd := resolutionFixture(2)
	pd.Entities[0].MovementMask = 3
	pd.Entities[0].PositionMask = 3
	pd.Entities[0].MovementReplicationRate = 20
	pd.Layout.Entity.Movement = true
	if err := generateCSharpProto(dir, "GolemEngine.Unity", "Generated", pd.Entities, pd.Commands, pd.WorldTypes, pd.Events, pd); err != nil {
		t.Fatal(err)
	}
	for _, entity := range pd.Entities {
		entity.GoPackage = "Generated"
		renderConsumerTemplate(t, dir, "csharp/client.cs.tmpl", entity.Name+"Synced.cs", entity)
	}
	for _, name := range []string{"PbReader.cs", "PbWriter.cs"} {
		data, err := os.ReadFile(filepath.Join(root, "golem-unity/Runtime/Codec", name))
		if err != nil {
			t.Fatal(err)
		}
		writeConsumerFile(t, dir, name, string(data))
	}
	writeConsumerFile(t, dir, "consumer.csproj", `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><OutputType>Exe</OutputType><TargetFramework>net8.0</TargetFramework><Nullable>disable</Nullable></PropertyGroup></Project>`)
	renderConsumerTemplate(t, dir, "csharp/manager.cs.tmpl", "EntityManager.cs", schema.SharedData{GoPackage: "Generated", Entities: pd.Entities})
	contracts, err := os.ReadFile(filepath.Join(root, "golem-unity/Runtime/Client/ClientContracts.cs"))
	if err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, "ClientContracts.cs", string(contracts))
	interpolation, err := os.ReadFile(filepath.Join(root, "golem-unity/Runtime/Client/MovementInterpolator.cs"))
	if err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, "MovementInterpolator.cs", string(interpolation))
	writeConsumerFile(t, dir, "ManagerContract.cs", csManagerContract)
	renderConsumerTemplate(t, dir, "csharp/world_manager.cs.tmpl", "WorldManager.cs", schema.SharedData{GoPackage: "Generated", WorldTypes: pd.WorldTypes})
	writeConsumerFile(t, dir, "WorldContract.cs", csWorldManagerContract)
	writeConsumerFile(t, dir, "CustomVarContract.cs", csCustomVarContract)
	writeConsumerFile(t, dir, "Program.cs", csCodecContract)
	runConsumer(t, dir, "dotnet", "run", "--project", "consumer.csproj", "--nologo")
}

const goCodecContract = `package generated
import("bytes";"reflect";"testing"; "github.com/demiurgos-hub/golem-engine/golem/pb")
func TestWireContract(t *testing.T) {
 zero:=float32(0); health:=int32(-3)
 d:=&ActorDelta{EntityId:7,Revision:11,PosX:&zero,Health:&health,Items:[]Item{},Scores:map[string]int32{}}
 want:=[]byte{8,7,21,0,0,0,0,192,62,11,32,5,82,0,90,0}
 if !bytes.Equal(d.Marshal(),want) { t.Fatalf("delta bytes: %x",d.Marshal()) }
 var got ActorDelta
 if err:=got.Unmarshal(want);err!=nil { t.Fatal(err) }
 if got.PosX==nil || *got.PosX!=0 || got.Health==nil || *got.Health!=-3 || got.Items==nil || len(got.Items)!=0 || got.Scores==nil || got.Secret!=nil { t.Fatalf("delta presence: %+v",got) }
 if len((&ActorState{}).Marshal())!=0 { t.Fatal("ordinary zero values must be omitted") }
 var state ActorState
 raw:=(&pb.Writer{}).Tag(77,2).String("unknown").Tag(4,0).Sint32(-3).Finish()
 if err:=state.Unmarshal(raw);err!=nil || state.Health!=-3 { t.Fatalf("unknown scalar field: %v",err) }
 if err:=state.Unmarshal([]byte{0x12,0xff});err==nil { t.Fatal("malformed payload must return a recovered error") }
 // Go keeps the last recognized oneof; unknown fields do not clear it.
 raw=(&pb.Writer{}).Tag(1,2).Bytes((&ActorState{EntityId:7}).Marshal()).Tag(2,2).Bytes(d.Marshal()).Tag(77,0).Int32(1).Finish()
 var envelope EntityUpdate
 if err:=envelope.Unmarshal(raw);err!=nil { t.Fatal(err) }
 if _,ok:=envelope.Payload.(*EntityUpdate_ActorDelta);!ok { t.Fatalf("oneof: %T",envelope.Payload) }
 command:=&MoveCommand{EntityId:7,Blob:[]byte{1,2},Item:Item{Id:3},Speed:1.5}
 if !bytes.Equal(command.Marshal(),[]byte{8,7,18,2,1,2,26,2,8,3,37,0,0,192,63}) { t.Fatalf("command bytes: %x",command.Marshal()) }
 var decoded MoveCommand
 if err:=decoded.Unmarshal(command.Marshal());err!=nil || decoded.Item.Id!=3 || decoded.Speed!=1.5 || !bytes.Equal(decoded.Blob,command.Blob) { t.Fatalf("nested command: %+v %v",decoded,err) }
 upgraded:=&MoveCommand{EntityId:7,Blob:[]byte{1,2},Item:Item{Id:3},Speed:1.5,Upgrade:Patch{Id:1,Data:[]byte{5}}}
 if !bytes.Equal(upgraded.Marshal(),[]byte{8,7,18,2,1,2,26,2,8,3,37,0,0,192,63,42,5,8,1,18,1,5}) { t.Fatalf("command with bytes in a custom type: %v",upgraded.Marshal()) }
 var decodedUpgrade MoveCommand
 if err:=decodedUpgrade.Unmarshal(upgraded.Marshal());err!=nil||!bytes.Equal(decodedUpgrade.Upgrade.Data,[]byte{5}) { t.Fatalf("custom bytes field: %+v %v",decodedUpgrade,err) }
 patchEvent:=&HitEvent{EntityId:7,Patch:Patch{Id:2,Data:[]byte{6,7}}}
 var decodedPatch HitEvent
 if err:=decodedPatch.Unmarshal(patchEvent.Marshal());err!=nil||!bytes.Equal(decodedPatch.Patch.Data,[]byte{6,7}) { t.Fatalf("event custom bytes field: %+v %v",decodedPatch,err) }
 recipeEvent:=&HitEvent{EntityId:7,Recipe:Recipe{Id:7,Inputs:[]Stack{{ItemId:1,Count:2}},Output:Stack{ItemId:9,Count:1},Tags:[]string{"w"},Weights:[]float32{0.5}}}
 if !bytes.Equal(recipeEvent.Marshal(),[]byte{8,7,50,24,8,7,26,4,8,1,16,2,34,4,8,9,16,1,42,2,1,119,50,4,0,0,0,63}) { t.Fatalf("event with nested type: %v",recipeEvent.Marshal()) }
 var decodedRecipe HitEvent
 if err:=decodedRecipe.Unmarshal(recipeEvent.Marshal());err!=nil||!reflect.DeepEqual(decodedRecipe.Recipe,recipeEvent.Recipe) { t.Fatalf("event nested type: %+v %v",decodedRecipe,err) }
 var stateDefaults ActorState
 if err:=stateDefaults.Unmarshal((&ActorState{Items:[]Item{{},{Id:2}}}).Marshal());err!=nil||len(stateDefaults.Items)!=2||stateDefaults.Items[0]!=(Item{}) { t.Fatalf("default element in a state list: %+v %v",stateDefaults.Items,err) }
 defaultEvent:=&HitEvent{EntityId:7,Recipe:Recipe{Inputs:[]Stack{{},{Count:2}}}}
 if !bytes.Equal(defaultEvent.Marshal(),[]byte{8,7,50,6,26,0,26,2,16,2}) { t.Fatalf("event with a default list element: %v",defaultEvent.Marshal()) }
 var decodedDefaults HitEvent
 if err:=decodedDefaults.Unmarshal(defaultEvent.Marshal());err!=nil||len(decodedDefaults.Recipe.Inputs)!=2 { t.Fatalf("default list element in an event: %+v %v",decodedDefaults.Recipe,err) }
 // Commands and events whose custom types hold string and bytes lists, as
 // every client must encode them.
 craft:=&CraftCommand{Recipe:Recipe{Id:7,Tags:[]string{"oak"},Inputs:[]Stack{{ItemId:1,Count:2}}},Patch:Patch{Chunks:[][]byte{{4}}}}
 if !bytes.Equal(craft.Marshal(),[]byte{10,4,26,2,1,4,18,14,8,7,26,4,8,1,16,2,42,4,3,111,97,107}) { t.Fatalf("command with string and bytes lists: %v",craft.Marshal()) }
 var decodedCraft CraftCommand
 if err:=decodedCraft.Unmarshal(craft.Marshal());err!=nil||!reflect.DeepEqual(decodedCraft,*craft) { t.Fatalf("command lists: %+v %v",decodedCraft,err) }
 tagEvent:=&HitEvent{EntityId:7,Recipe:Recipe{Tags:[]string{"oak"}},Patch:Patch{Chunks:[][]byte{{4}}}}
 if !bytes.Equal(tagEvent.Marshal(),[]byte{8,7,42,4,26,2,1,4,50,6,42,4,3,111,97,107}) { t.Fatalf("event with string and bytes lists: %v",tagEvent.Marshal()) }
 yielded:=&MoveCommand{EntityId:7,Blob:[]byte{1,2},Item:Item{Id:3},Speed:1.5,Yield:Stack{ItemId:4,Count:5}}
 if !bytes.Equal(yielded.Marshal(),[]byte{8,7,18,2,1,2,26,2,8,3,37,0,0,192,63,50,4,8,4,16,5}) { t.Fatalf("command with nested type: %v",yielded.Marshal()) }
 event:=&HitEvent{EntityId:7,Amount:-9,Blob:[]byte{4},Item:Item{Id:2}}
 var decodedEvent HitEvent
 if err:=decodedEvent.Unmarshal(event.Marshal());err!=nil || decodedEvent.Amount!=-9 || decodedEvent.Item.Id!=2 { t.Fatalf("event: %+v %v",decodedEvent,err) }
 repeated:=(&pb.Writer{}).Tag(1,2).Bytes((&ActorState{EntityId:7}).Marshal()).Tag(1,2).Bytes((&ActorState{EntityId:9}).Marshal()).Finish()
 if err:=envelope.Unmarshal(repeated);err!=nil||envelope.Payload.(*EntityUpdate_ActorState).ActorState.EntityId!=9 { t.Fatal("repeated variant") }
 if err:=envelope.Unmarshal([]byte{10,2,18,255});err==nil { t.Fatal("nested error must propagate") }
 var commands ClientMessage
 if err:=commands.Unmarshal((&ClientMessage{Payload:&ClientMessage_MoveCommand{MoveCommand:command}}).Marshal());err!=nil||commands.Payload.(*ClientMessage_MoveCommand).MoveCommand.EntityId!=7 { t.Fatal("command envelope") }
 var events ServerEvent
 if err:=events.Unmarshal((&ServerEvent{Payload:&ServerEvent_HitEvent{HitEvent:event}}).Marshal());err!=nil||events.Payload.(*ServerEvent_HitEvent).HitEvent.Amount!=-9 { t.Fatal("event envelope") }
 // Reusing a decoder preserves absent fields and appends repeated values.
 first:=(&ActorState{Flags:[]bool{true}}).Marshal()
 if err:=state.Unmarshal(first);err!=nil { t.Fatal(err) };if err:=state.Unmarshal(first);err!=nil { t.Fatal(err) }
 if len(state.Flags)!=2 { t.Fatal("decoder reuse changed") }
 // Characterize deferred collection discrepancies, without repairing them.
 goStrings:=(&ActorState{Labels:[]string{"x"}}).Marshal()
 if !bytes.Equal(goStrings,[]byte{98,2,1,'x'}) { t.Fatalf("Go string framing: %x",goStrings) }
 if err:=(&ActorState{}).Unmarshal([]byte{98,1,'x'});err==nil { t.Fatal("legacy JS string framing unexpectedly accepted") }
 // A delta's all-default element is written as the default-element marker
 // and kept; an emptied list still clears (custom_var_consumers_test.go).
 var emptyCustom ActorDelta
 if err:=emptyCustom.Unmarshal((&ActorDelta{Items:[]Item{{}}}).Marshal());err!=nil || len(emptyCustom.Items)!=1 { t.Fatal("default custom element in a delta was not kept") }
 // Bytes vars: a single value, a list and a dict value, as servers send them.
 // List elements use the same inner framing as string lists.
 blobs:=(&ActorState{Blob:[]byte{1,2},Chunks:[][]byte{{1},{}},NamedBlobs:map[string][]byte{"a":{4}}}).Marshal()
 if !bytes.Equal(blobs,[]byte{114,2,1,2,138,1,2,1,1,138,1,1,0,146,1,6,10,1,97,18,1,4}) { t.Fatalf("bytes vars: %v",blobs) }
 var blobState ActorState
 if err:=blobState.Unmarshal(blobs);err!=nil||!bytes.Equal(blobState.Blob,[]byte{1,2})||len(blobState.Chunks)!=2||len(blobState.Chunks[1])!=0||!bytes.Equal(blobState.NamedBlobs["a"],[]byte{4}) { t.Fatalf("bytes vars decode: %+v %v",blobState,err) }
 empty:=[]byte{}
 if got:=(&ActorDelta{Blob:&empty}).Marshal();!bytes.Equal(got,[]byte{114,0}) { t.Fatalf("empty bytes delta: %v",got) }
 var blobDelta ActorDelta
 if err:=blobDelta.Unmarshal([]byte{114,0});err!=nil||blobDelta.Blob==nil||len(*blobDelta.Blob)!=0||blobDelta.SecretBlob!=nil { t.Fatalf("empty bytes delta decode: %+v %v",blobDelta,err) }
 entry:=[]byte{10,1,'a',24,16,16,7}
 var mapped ActorState
 if err:=mapped.Unmarshal((&pb.Writer{}).Tag(11,2).Bytes(entry).Finish());err!=nil || mapped.Scores["a"]!=16 { t.Fatalf("Go unknown map field characterization: %+v %v",mapped.Scores,err) }
}
`

const goWorldContract = `package generated
import("bytes";"os";"path/filepath";"reflect";"strings";"testing")
func TestWorldSources(t *testing.T) {
 dir:=t.TempDir()
 write:=func(name,body string)string{p:=filepath.Join(dir,name);if err:=os.WriteFile(p,[]byte(body),0600);err!=nil{t.Fatal(err)};return p}
 path:=write("tiled.json","{\"properties\":[{\"name\":\"speed\",\"type\":\"float\",\"value\":1.5}]}")
 tiled,err:=LoadTiledMapData(path);if err!=nil||tiled.Speed!=1.5||len(tiled.TileData)==0{t.Fatalf("Tiled: %+v %v",tiled,err)}
 path=write("world.ldtk","{\"levels\":[{\"fieldInstances\":[{\"__identifier\":\"limit\",\"__type\":\"Int\",\"__value\":19}]}]}")
 ldtk,err:=LoadLDtkMapData(path);if err!=nil||ldtk.Limit!=19||ldtk.MapUrl!="/maps/world.ldtk"{t.Fatalf("LDtk: %+v %v",ldtk,err)}
 path=write("catalog.yaml","- id: 1\n  label: first\n  value: 2.5\n- id: '1'\n  label: second\n  value: '3.5'\n")
 catalog,err:=LoadCatalogData(path);if err!=nil||len(catalog.Items)!=1||catalog.Items[1].Label!="second"||catalog.Items[1].Value!=3.5{t.Fatalf("catalog coercion: %+v %v",catalog,err)}
 list,err:=LoadItemListData(path);if err!=nil||len(list.Items)!=2||list.Items[0].Value!=2.5{t.Fatalf("catalog list: %+v %v",list,err)}
 arena:=&ArenaData{Counts:[]int32{3},Items:map[string]Item{"a":{Id:2}}}
 want:=[]byte{10,1,3,18,7,10,1,'a',18,2,8,2}
 if !bytes.Equal(arena.Marshal(),want){t.Fatalf("world map/list bytes: %x",arena.Marshal())}
 var decoded ArenaData;if err:=decoded.Unmarshal(want);err!=nil||decoded.Counts[0]!=3||decoded.Items["a"].Id!=2{t.Fatalf("world decode: %+v %v",decoded,err)}
 blobArena:=&ArenaData{Raw:[]byte{1},Layers:[][]byte{{2},{}},Patches:map[string]Patch{"p":{Id:1,Data:[]byte{3}}}}
 if got:=blobArena.Marshal();!bytes.Equal(got,[]byte{26,2,1,2,26,1,0,42,10,10,1,112,18,5,8,1,18,1,3,50,1,1}){t.Fatalf("world bytes fields: %v",got)}
 var blobDecoded ArenaData;if err:=blobDecoded.Unmarshal(blobArena.Marshal());err!=nil||!bytes.Equal(blobDecoded.Raw,[]byte{1})||len(blobDecoded.Layers)!=2||!bytes.Equal(blobDecoded.Patches["p"].Data,[]byte{3}){t.Fatalf("world bytes decode: %+v %v",blobDecoded,err)}
 // Catalog entries with nested and list fields, loaded strictly.
 path=write("recipes.yaml","- id: 7\n  name: plank\n  inputs:\n    - item_id: 1\n      count: 2\n    - {item_id: 3, count: '4'}\n  output: {item_id: 9, count: 1}\n  tags: [wood, basic]\n  weights: [0.5, 2]\n- id: 8\n  name: empty\n  output: ~\n")
 recipes,err:=LoadRecipesData(path);if err!=nil{t.Fatal(err)}
 plank:=recipes.Items[7]
 if plank.Name!="plank"||len(plank.Inputs)!=2||plank.Inputs[1]!=(Stack{ItemId:3,Count:4})||plank.Output!=(Stack{ItemId:9,Count:1})||!reflect.DeepEqual(plank.Tags,[]string{"wood","basic"})||!reflect.DeepEqual(plank.Weights,[]float32{0.5,2}){t.Fatalf("nested catalog entry: %+v",plank)}
 if empty:=recipes.Items[8];empty.Inputs!=nil||empty.Output!=(Stack{}){t.Fatalf("absent and null fields: %+v",empty)}
 var recipesBack RecipesData;if err:=recipesBack.Unmarshal(recipes.Marshal());err!=nil||!reflect.DeepEqual(&recipesBack,recipes){t.Fatalf("nested catalog round trip: %+v %v",recipesBack,err)}
 one:=(&RecipesData{Items:map[int32]Recipe{7:plank}}).Marshal()
 if !bytes.Equal(one,[]byte{10,58,8,7,18,54,8,7,18,5,112,108,97,110,107,26,4,8,1,16,2,26,4,8,3,16,4,34,4,8,9,16,1,42,5,4,119,111,111,100,42,6,5,98,97,115,105,99,50,4,0,0,0,63,50,4,0,0,0,64}){t.Fatalf("nested catalog bytes: %v",one)}
 // An element with every field at its default survives load and the wire.
 defaults,err:=LoadRecipesData(write("defaults.yaml","- id: 1\n  inputs: [{}, {count: 2}]\n"));if err!=nil{t.Fatal(err)}
 if in:=defaults.Items[1].Inputs;len(in)!=2||in[0]!=(Stack{})||in[1].Count!=2{t.Fatalf("default list element on load: %+v",in)}
 var defaultsBack RecipesData;if err:=defaultsBack.Unmarshal(defaults.Marshal());err!=nil||len(defaultsBack.Items[1].Inputs)!=2{t.Fatalf("default list element on the wire: %+v %v",defaultsBack.Items[1].Inputs,err)}
 for yaml,want:=range map[string]string{
  "- id: 1\n  colour: red\n":"entry 1.colour: Recipe has no field \"colour\"",
  "- id: 1\n  inputs: 3\n":"entry 1.inputs: want a list, got a number",
  "- id: 1\n  inputs:\n    - item_id: x\n":"entry 1.inputs[0].item_id: want an integer",
  "- id: 1\n  output: {item_id: 1, extra: 2}\n":"entry 1.output.extra: Stack has no field \"extra\"",
  "- id: 1\n  name: 5\n":"entry 1.name: want a string, got a number",
  "- id: 1\n  output: {count: -1}\n":"entry 1.output.count: -1 is negative",
  "- id: 1\n- id: 3000000000\n":"entry 2.id: 3000000000 is out of range",
  "- id: 1\n  weights: [heavy]\n":"entry 1.weights[0]: want a number",
  "- 5\n":"entry 1: want a mapping of Recipe fields, got a number",
  "- id: 1\n  weights: [1e100]\n":"entry 1.weights[0]: 1e100 is out of range",
  "- id: 1\n  weights: ['1e100']\n":"entry 1.weights[0]: want a number",
  "- id: 1\n  typo: null\n":"entry 1.typo: Recipe has no field \"typo\"",
  "- id: 1\n  id: 2\n":"entry 1.id: field given twice",
  "- id: 1.5\n":"entry 1.id: want a whole number, got 1.5",
  "- id: '0x10'\n":"entry 1.id: want an integer",
 }{
  if _,err:=LoadRecipesData(write("bad.yaml",yaml));err==nil||!strings.Contains(err.Error(),want){t.Errorf("%q: %v, want %q",yaml,err,want)}
 }
 // 64-bit integers load from their exact text, whatever their spelling.
 serials,err:=LoadSerialsData(write("serials.yaml","- id: 9007199254740993.0\n  offset: -9223372036854775808\n- id: '18446744073709551615'\n- id: 1e3\n  offset: ~\n"))
 if err!=nil{t.Fatal(err)}
 if s,ok:=serials.Items[9007199254740993];!ok||s.Offset!=-9223372036854775808||len(serials.Items)!=3{t.Fatalf("exact 64-bit catalog values: %+v",serials.Items)}
 if _,ok:=serials.Items[18446744073709551615];!ok{t.Fatal("max uint64 key")}
 if _,ok:=serials.Items[1000];!ok{t.Fatal("1e3 key")}
 for yaml,want:=range map[string]string{
  "- id: 18446744073709551616\n":"entry 1.id: 18446744073709551616 is out of range",
  "- id: 1.8446744073709551616e19\n":"entry 1.id: 18446744073709551616 is out of range",
  "- id: -1\n":"entry 1.id: -1 is negative",
  "- id: 1\n  offset: 9223372036854775808\n":"entry 1.offset: 9223372036854775808 is out of range",
 }{
  if _,err:=LoadSerialsData(write("bad.yaml",yaml));err==nil||!strings.Contains(err.Error(),want){t.Errorf("%q: %v, want %q",yaml,err,want)}
 }
 raw,err:=arena.MarshalUpdate();if err!=nil{t.Fatal(err)}
 var update WorldUpdate;if err:=update.Unmarshal(raw);err!=nil{t.Fatal(err)}
 if _,ok:=update.Payload.(*WorldUpdate_ArenaData);!ok{t.Fatalf("world envelope: %T",update.Payload)}
}
`

const goClientContract = `package generated
import "testing"
func TestClientPresence(t *testing.T) {
 s:=NewSyncedActor(7);s.ApplyState(&ActorState{EntityId:7,Health:8,Secret:"keep",Items:[]Item{{Id:1}}})
 zero:=int32(0);s.ApplyDelta(&ActorDelta{Revision:9,Health:&zero,Items:[]Item{}})
 if s.Health()!=0 || s.Secret()!="keep" || len(s.Items())!=0 || s.Revision()!=9 { t.Fatal("delta application changed") }
 s.ApplyState(&ActorState{EntityId:7,Blob:[]byte{1,2},SecretBlob:[]byte{3}})
 empty:=[]byte{};s.ApplyDelta(&ActorDelta{Revision:10,Blob:&empty})
 if len(s.Blob())!=0 || string(s.SecretBlob())!="" { t.Fatalf("bytes delta application: %v %v",s.Blob(),s.SecretBlob()) }
}
`

// goSnapshotReuseContract checks which generated types opt in to snapshot
// record reuse, and that a type that cannot (it has a dict var) is captured
// again after its constructor map changes behind its revision.
const goSnapshotReuseContract = `package generated
import("context";"testing";"github.com/demiurgos-hub/golem-engine/golem";"github.com/demiurgos-hub/golem-engine/golem/snapshot")
func TestSnapshotReuseOptIn(t *testing.T) {
 if _,ok:=any(&SyncedActor{}).(snapshot.ReusableRecord);ok { t.Fatal("Actor has list and dict vars and must not opt in") }
 if r,ok:=any(&SyncedBeacon{}).(snapshot.ReusableRecord);!ok||!r.ReusableSnapshotRecord() { t.Fatal("Beacon sets snapshot_reuse") }
 srv:=golem.NewServer(golem.ServerConfig{ReuseSnapshotRecords:true})
 scores:=map[string]int32{"a":1}
 a:=&SyncedActor{entityID:7,scores:scores}
 if err:=srv.CreateEntity(a);err!=nil { t.Fatal(err) }
 if _,err:=srv.CaptureSnapshot("fp");err!=nil { t.Fatal(err) }
 scores["a"]=9
 data,err:=srv.CaptureSnapshotOnTick(context.Background(),"fp");if err!=nil { t.Fatal(err) }
 records,err:=snapshot.Decode(data,"fp");if err!=nil||len(records)!=1 { t.Fatal(records,err) }
 var u EntityUpdate;if err:=u.Unmarshal(records[0].StateData);err!=nil { t.Fatal(err) }
 if got:=u.Payload.(*EntityUpdate_ActorState).ActorState.Scores["a"];got!=9 { t.Fatalf("cached capture kept the old map value %d", got) }
}

// A cached capture of an opted-in entity matches FullUpdate after a write
// through a bytes getter and after ApplyState with new bytes at the same
// revision.
func TestSnapshotReuseStaysFresh(t *testing.T) {
 srv:=golem.NewServer(golem.ServerConfig{ReuseSnapshotRecords:true})
 b:=NewSyncedBlobby(0,0,[]byte{1},21)
 if err:=srv.CreateEntity(b);err!=nil { t.Fatal(err) }
 captured:=func(step string){
  t.Helper()
  data,err:=srv.CaptureSnapshot("fp");if err!=nil { t.Fatal(err) }
  records,err:=snapshot.Decode(data,"fp");if err!=nil||len(records)!=1 { t.Fatal(records,err) }
  full,_:=b.FullUpdate()
  if string(records[0].StateData)!=string(full) { t.Fatalf("%s: cached capture differs from FullUpdate", step) }
 }
 captured("prime")
 b.Bytes()[0]=8
 captured("after a write through the getter")
 st:=b.FullState();st.Bytes=[]byte{9};b.ApplyState(st)
 if b.Bytes()[0]!=9 { t.Fatal("ApplyState did not apply") }
 captured("after ApplyState at the same revision")
}
`

// goBytesContract round-trips bytes vars through the generated server entity:
// setters copy, full and public full updates, deltas with owner redaction,
// and ApplyState, which RestoreEntity uses to restore snapshots.
const goBytesContract = `package generated
import("bytes";"reflect";"testing")
func decodeActor(t *testing.T,raw []byte)*EntityUpdate{
 t.Helper();var u EntityUpdate;if err:=u.Unmarshal(raw);err!=nil{t.Fatal(err)};return &u
}
func TestBytesVars(t *testing.T) {
 s:=&SyncedActor{entityID:7}
 in:=[]byte{1,2,3}
 s.SetBlob(in);in[0]=99
 if !bytes.Equal(s.Blob(),[]byte{1,2,3}) { t.Fatalf("SetBlob kept the caller's slice: %v",s.Blob()) }
 rev:=s.StateRevision()
 s.SetBlob([]byte{1,2,3})
 if s.StateRevision()!=rev { t.Fatal("equal bytes changed the revision") }
 s.SetSecretBlob([]byte{5})
 s.SetChunks([][]byte{{1},{},{2,3}})
 s.SetNamedBlobs(map[string][]byte{"a":{4},"b":{}})
 d:=decodeActor(t,mustFlush(t,s)).Payload.(*EntityUpdate_ActorDelta).ActorDelta
 if d.Blob==nil||!bytes.Equal(*d.Blob,[]byte{1,2,3})||d.SecretBlob==nil||!bytes.Equal(*d.SecretBlob,[]byte{5}) { t.Fatalf("delta: %+v",d) }
 if len(d.Chunks)!=3||!bytes.Equal(d.Chunks[2],[]byte{2,3})||!bytes.Equal(d.NamedBlobs["a"],[]byte{4}) { t.Fatalf("delta collections: %+v",d) }
 mask:=actorFieldBlob|actorFieldSecretBlob
 if s.PublicReplicationMask(mask)!=actorFieldBlob { t.Fatal("owner-only bytes not redacted from the public mask") }
 raw,err:=s.MarshalDeltaMask(s.PublicReplicationMask(mask));if err!=nil { t.Fatal(err) }
 pd:=decodeActor(t,raw).Payload.(*EntityUpdate_ActorDelta).ActorDelta
 if pd.Blob==nil||pd.SecretBlob!=nil { t.Fatalf("public delta: %+v",pd) }
 s.SetBlob(nil)
 d=decodeActor(t,mustFlush(t,s)).Payload.(*EntityUpdate_ActorDelta).ActorDelta
 if d.Blob==nil||len(*d.Blob)!=0 { t.Fatalf("clearing bytes must send an empty value: %+v",d.Blob) }
 s.SetBlob([]byte{8,9})
 full,err:=s.FullUpdate();if err!=nil { t.Fatal(err) }
 st:=decodeActor(t,full).Payload.(*EntityUpdate_ActorState).ActorState
 if !bytes.Equal(st.Blob,[]byte{8,9})||!bytes.Equal(st.SecretBlob,[]byte{5})||len(st.Chunks)!=3||!bytes.Equal(st.NamedBlobs["a"],[]byte{4}) { t.Fatalf("full state: %+v",st) }
 public,err:=s.PublicFullUpdate();if err!=nil { t.Fatal(err) }
 ps:=decodeActor(t,public).Payload.(*EntityUpdate_ActorState).ActorState
 if !bytes.Equal(ps.Blob,[]byte{8,9})||ps.SecretBlob!=nil { t.Fatalf("public full state: %+v",ps) }
 restored:=&SyncedActor{};restored.ApplyState(st)
 again,err:=restored.FullUpdate();if err!=nil { t.Fatal(err) }
 // Compare decoded states: maps encode in random order.
 if rs:=decodeActor(t,again).Payload.(*EntityUpdate_ActorState).ActorState;!reflect.DeepEqual(rs,st) { t.Fatalf("ApplyState did not restore the bytes vars: %+v",rs) }
 if !reflect.DeepEqual(restored.Chunks(),st.Chunks) { t.Fatal("restored chunks") }
 seed:=[]byte{6}
 once:=NewSyncedActor(0,0ACTOR_NEW_ARGS)
 seed[0]=0
 if !bytes.Equal(once.Seed(),[]byte{6}) { t.Fatalf("constructor kept the caller's slice: %v",once.Seed()) }
}
func mustFlush(t *testing.T,s *SyncedActor)[]byte{
 t.Helper();raw,err:=s.FlushUpdate();if err!=nil||raw==nil{t.Fatalf("flush: %v %v",raw,err)};return raw
}
`

const goFullStateContract = `package generated
import("bytes";"testing";"sync";"github.com/demiurgos-hub/golem-engine/golem/pb")
func TestFullStateProjection(t *testing.T) {
 s:=&SyncedActor{entityID:7,health:8,secret:"private",token:"once-private",items:[]Item{{Id:1}},revision:11,dirty:9,lastFlushMask:3}
 authoritative:=s.FullState()
 if authoritative.Secret!="private" || authoritative.Token!="once-private" { t.Fatal("authoritative redaction") }
 authoritative.Items[0].Id=4
 if s.items[0].Id!=4 { t.Fatal("full state collection alias behavior changed") }
 raw,err:=s.PublicFullUpdate();if err!=nil { t.Fatal(err) }
 var update EntityUpdate;if err:=update.Unmarshal(raw);err!=nil { t.Fatal(err) }
 public:=update.Payload.(*EntityUpdate_ActorState).ActorState
 if public.Secret!="" || public.Token!="" || public.Health!=8 || public.Revision!=11 { t.Fatalf("public projection: %+v",public) }
 raw,err=s.FullUpdate();if err!=nil { t.Fatal(err) }
 want:=(&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:authoritative}}).Marshal()
 if !bytes.Equal(raw,want) { t.Fatal("full update envelope changed") }
 if s.dirty!=9 || s.lastFlushMask!=3 || s.revision!=11 { t.Fatal("projection mutated bookkeeping") }
 compact,err:=s.MarshalCompactDeltaMask(actorFieldHealth);if err!=nil { t.Fatal(err) }
 reader:=pb.NewReader(compact)
 if reader.Int64()!=7 || reader.Uint64()!=11 || reader.Uint64()!=actorFieldHealth { t.Fatal("compact headers changed") }
 var wg sync.WaitGroup
 for i:=0;i<2;i++ { wg.Add(1);go func(){defer wg.Done();for n:=0;n<100;n++ { s.SetHealth(int32(n));s.FullState();s.PublicFullUpdate() }}() };wg.Wait()
}
`

const jsCodecContract = `import assert from 'node:assert/strict';
import {PbWriter} from 'golem-engine';
import {ActorState,ActorDelta,EntityUpdate,MoveCommand,PingCommand,CraftCommand,ClientMessage} from './out/entities_pb.js';
import {HitEvent} from './out/events_pb.js';
import {ArenaData,RecipesData} from './out/world_pb.js';
import {SyncedActor} from './out/ActorSynced.js';
const d=Object.assign(new ActorDelta(),{entityId:7,revision:11,posX:0,health:-3,items:[],scores:{}});
const want=[8,7,21,0,0,0,0,192,62,11,32,5,82,0,90,0];
assert.deepEqual([...ActorDelta.encode(d)],want);
const decoded=ActorDelta.decode(Uint8Array.from(want));
assert.equal(decoded.secret,undefined);assert.equal(decoded.posX,0);assert.deepEqual(decoded.items,[]);assert.deepEqual(decoded.scores,{});
assert.equal(ActorState.encode(new ActorState()).length,0);
const raw=new PbWriter().tag(1,2).bytes(ActorState.encode(Object.assign(new ActorState(),{entityId:7}))).tag(2,2).bytes(ActorDelta.encode(d)).tag(77,0).int32(1).finish();
const envelope=EntityUpdate.decode(raw);assert.equal(envelope.actorState.entityId,7);assert.equal(envelope.actorDelta.health,-3);
const command=Object.assign(new MoveCommand(),{entityId:7,blob:Uint8Array.from([1,2]),item:{id:3,label:'',value:0},speed:1.5});
assert.deepEqual([...MoveCommand.encode(command)],[8,7,18,2,1,2,26,2,8,3,37,0,0,192,63]);
const multiple=ClientMessage.encode({move:command,ping:new PingCommand()});assert.deepEqual([...multiple.slice(-2)],[18,0]);
const repeated=new PbWriter().tag(1,2).bytes(Uint8Array.from([8,7])).tag(1,2).bytes(Uint8Array.from([8,9])).finish();assert.equal(EntityUpdate.decode(repeated).actorState.entityId,9);
assert.throws(()=>EntityUpdate.decode(Uint8Array.from([10,2,18,255])));
const event=Object.assign(new HitEvent(),{entityId:7,amount:-9,blob:Uint8Array.from([4]),item:{id:2,label:'',value:0}});
assert.equal(HitEvent.decode(HitEvent.encode(event)).item.id,2);
const model=new SyncedActor(7);model.applyState(Object.assign(new ActorState(),{health:8,secret:'keep',items:[{id:1,label:'',value:0}]}));model.applyDelta(d);
assert.equal(model.health,-3);assert.equal(model.secret,'keep');assert.deepEqual(model.items,[]);
// Deferred: JS string-list writes differ from Go and its own inner-reader decoder.
const strings=ActorState.encode(Object.assign(new ActorState(),{labels:['x']}));assert.deepEqual([...strings],[98,1,120]);assert.throws(()=>ActorState.decode(strings));
assert.deepEqual(ActorState.decode(Uint8Array.from([98,2,1,120])).labels,['x']);
assert.deepEqual(ActorDelta.decode(ActorDelta.encode(Object.assign(new ActorDelta(),{items:[{id:0,label:'',value:0}]}))).items,[{id:0,label:'',value:0}]);
const map=new PbWriter().tag(11,2).bytes(Uint8Array.from([10,1,97,24,16,16,7])).finish();assert.equal(ActorState.decode(map).scores.a,7);
// Bytes vars as the Go server encodes them (see TestWireContract).
const blobs=ActorState.decode(Uint8Array.from([114,2,1,2,138,1,2,1,1,138,1,1,0,146,1,6,10,1,97,18,1,4]));
assert.deepEqual([...blobs.blob],[1,2]);assert.equal(blobs.chunks.length,2);assert.deepEqual([...blobs.chunks[0]],[1]);assert.equal(blobs.chunks[1].length,0);assert.deepEqual([...blobs.namedBlobs.a],[4]);
const blobDelta=ActorDelta.decode(Uint8Array.from([114,0]));assert.equal(blobDelta.blob.length,0);assert.equal(blobDelta.secretBlob,undefined);
const upgraded=Object.assign(new MoveCommand(),{entityId:7,blob:Uint8Array.from([1,2]),item:{id:3,label:'',value:0},speed:1.5,upgrade:{id:1,data:Uint8Array.from([5]),chunks:[]}});
assert.deepEqual([...MoveCommand.encode(upgraded)],[8,7,18,2,1,2,26,2,8,3,37,0,0,192,63,42,5,8,1,18,1,5]);
const arena=ArenaData.decode(Uint8Array.from([26,2,1,2,26,1,0,42,10,10,1,112,18,5,8,1,18,1,3,50,1,1]));
assert.deepEqual([...arena.raw],[1]);assert.equal(arena.layers.length,2);assert.deepEqual([...arena.layers[0]],[2]);assert.deepEqual([...arena.patches.p.data],[3]);
// Nested custom types and their lists, as the Go server encodes them.
const recipes=RecipesData.decode(Uint8Array.from([10,58,8,7,18,54,8,7,18,5,112,108,97,110,107,26,4,8,1,16,2,26,4,8,3,16,4,34,4,8,9,16,1,42,5,4,119,111,111,100,42,6,5,98,97,115,105,99,50,4,0,0,0,63,50,4,0,0,0,64]));
const plank=recipes.items[7];
assert.equal(plank.name,'plank');assert.deepEqual(plank.inputs,[{itemId:1,count:2},{itemId:3,count:4}]);assert.deepEqual(plank.output,{itemId:9,count:1});
assert.deepEqual(plank.tags,['wood','basic']);assert.deepEqual(plank.weights,[0.5,2]);
const recipeEvent=HitEvent.decode(Uint8Array.from([8,7,50,24,8,7,26,4,8,1,16,2,34,4,8,9,16,1,42,2,1,119,50,4,0,0,0,63]));
assert.deepEqual(recipeEvent.recipe,{id:7,name:'',inputs:[{itemId:1,count:2}],output:{itemId:9,count:1},tags:['w'],weights:[0.5]});
assert.deepEqual(new HitEvent().recipe,{id:0,name:'',inputs:[],output:{itemId:0,count:0},tags:[],weights:[]});
assert.deepEqual(HitEvent.decode(Uint8Array.from([8,7,50,6,26,0,26,2,16,2])).recipe.inputs,[{itemId:0,count:0},{itemId:0,count:2}]);
// Clients encode string and bytes lists in custom types as Go does.
const recipe={id:7,name:'',inputs:[{itemId:1,count:2}],output:{itemId:0,count:0},tags:['oak'],weights:[]};
const craft=Object.assign(new CraftCommand(),{recipe,patch:{id:0,data:new Uint8Array(),chunks:[Uint8Array.from([4])]}});
assert.deepEqual([...CraftCommand.encode(craft)],[10,4,26,2,1,4,18,14,8,7,26,4,8,1,16,2,42,4,3,111,97,107]);
const tagEvent=Object.assign(new HitEvent(),{entityId:7,recipe:{...recipe,id:0,inputs:[]},patch:{id:0,data:new Uint8Array(),chunks:[Uint8Array.from([4])]}});
assert.deepEqual([...HitEvent.encode(tagEvent)],[8,7,42,4,26,2,1,4,50,6,42,4,3,111,97,107]);
assert.deepEqual(HitEvent.decode(HitEvent.encode(tagEvent)).recipe.tags,['oak']);
const yielded=Object.assign(new MoveCommand(),{entityId:7,blob:Uint8Array.from([1,2]),item:{id:3,label:'',value:0},speed:1.5,yield:{itemId:4,count:5}});
assert.deepEqual([...MoveCommand.encode(yielded)],[8,7,18,2,1,2,26,2,8,3,37,0,0,192,63,50,4,8,4,16,5]);
const blobModel=new SyncedActor(7);blobModel.applyState(blobs);assert.deepEqual([...blobModel.blob],[1,2]);blobModel.applyDelta(blobDelta);assert.equal(blobModel.blob.length,0);assert.deepEqual([...blobModel.namedBlobs.a],[4]);
console.log('generated JS codec contracts passed');
`

const csCodecContract = `using System;using System.Linq;using System.Collections.Generic;using Generated;using GolemEngine.Unity;
class Program {
 static void Check(bool condition,string message){if(!condition)throw new Exception(message);}
 static void Main(){
 ManagerContract.Run();
 WorldContract.Run();
 CustomVarContract.Run();
 var d=new ActorDelta{EntityId=7,Revision=11,PosX=0,Health=-3,Items=new List<Item>(),Scores=new Dictionary<string,int>()};
 var want=new byte[]{8,7,21,0,0,0,0,192,62,11,32,5,82,0,90,0};Check(ActorDelta.Encode(d).SequenceEqual(want),"delta bytes");
 var decoded=ActorDelta.Decode(want);Check(decoded.Secret==null&&decoded.PosX==0&&decoded.Items.Count==0&&decoded.Scores.Count==0,"presence");
 Check(ActorState.Encode(new ActorState()).Length==0,"omit zeros");
 var raw=new PbWriter().Tag(1,2).Bytes(ActorState.Encode(new ActorState{EntityId=7})).Tag(2,2).Bytes(ActorDelta.Encode(d)).Tag(77,0).Int32(1).Finish();
 var envelope=EntityUpdate.Decode(raw);Check(envelope.ActorState.EntityId==7&&envelope.ActorDelta.Health==-3,"multiple variants");
 var ev=new HitEvent{EntityId=7,Amount=-9,Blob=new byte[]{4},Item=new Item{Id=2}};Check(HitEvent.Decode(HitEvent.Encode(ev)).Item.Id==2,"nested event");
 var command=new MoveCommand{EntityId=7,Blob=new byte[]{1,2},Item=new Item{Id=3},Speed=1.5f};Check(MoveCommand.Encode(command).SequenceEqual(new byte[]{8,7,18,2,1,2,26,2,8,3,37,0,0,192,63}),"command bytes");
 var multiple=ClientMessage.Encode(new ClientMessage{Move=command,Ping=new PingCommand()});Check(multiple.TakeLast(2).SequenceEqual(new byte[]{18,0}),"multiple command properties");
 var repeated=new PbWriter().Tag(1,2).Bytes(new byte[]{8,7}).Tag(1,2).Bytes(new byte[]{8,9}).Finish();Check(EntityUpdate.Decode(repeated).ActorState.EntityId==9,"repeated variant");
 bool nestedFailed=false;try{EntityUpdate.Decode(new byte[]{10,2,18,255});}catch{nestedFailed=true;}Check(nestedFailed,"nested malformed payload");
 var model=new SyncedActor(7);model.ApplyState(new ActorState{Health=8,Secret="keep",Items=new List<Item>{new Item{Id=1}}});model.ApplyDelta(d);Check(model.Health==-3&&model.Secret=="keep"&&model.Items.Count==0,"delta application");
 var strings=ActorState.Encode(new ActorState{Labels=new List<string>{"x"}});Check(strings.SequenceEqual(new byte[]{98,1,120}),"legacy string framing");
 bool failed=false;try{ActorState.Decode(strings);}catch{failed=true;}Check(failed,"legacy string decoder");
 Check(ActorState.Decode(new byte[]{98,2,1,120}).Labels[0]=="x","Go string framing");
 Check(ActorDelta.Decode(ActorDelta.Encode(new ActorDelta{Items=new List<Item>{new Item()}})).Items.Count==1,"default custom element kept in a delta");
 var map=new PbWriter().Tag(11,2).Bytes(new byte[]{10,1,97,24,16,16,7}).Finish();Check(ActorState.Decode(map).Scores["a"]==7,"unknown map entry field");
 var blobs=ActorState.Decode(new byte[]{114,2,1,2,138,1,2,1,1,138,1,1,0,146,1,6,10,1,97,18,1,4});
 Check(blobs.Blob.SequenceEqual(new byte[]{1,2})&&blobs.Chunks.Count==2&&blobs.Chunks[0].SequenceEqual(new byte[]{1})&&blobs.Chunks[1].Length==0&&blobs.NamedBlobs["a"].SequenceEqual(new byte[]{4}),"bytes vars");
 var blobDelta=ActorDelta.Decode(new byte[]{114,0});Check(blobDelta.Blob!=null&&blobDelta.Blob.Length==0&&blobDelta.SecretBlob==null,"empty bytes delta");
 var upgraded=new MoveCommand{EntityId=7,Blob=new byte[]{1,2},Item=new Item{Id=3},Speed=1.5f,Upgrade=new Patch{Id=1,Data=new byte[]{5}}};Check(MoveCommand.Encode(upgraded).SequenceEqual(new byte[]{8,7,18,2,1,2,26,2,8,3,37,0,0,192,63,42,5,8,1,18,1,5}),"command custom bytes field");
 var arena=ArenaData.Decode(new byte[]{26,2,1,2,26,1,0,42,10,10,1,112,18,5,8,1,18,1,3,50,1,1});Check(arena.Raw.SequenceEqual(new byte[]{1})&&arena.Layers.Count==2&&arena.Layers[0].SequenceEqual(new byte[]{2})&&arena.Patches["p"].Data.SequenceEqual(new byte[]{3}),"world bytes fields");
 var recipes=RecipesData.Decode(new byte[]{10,58,8,7,18,54,8,7,18,5,112,108,97,110,107,26,4,8,1,16,2,26,4,8,3,16,4,34,4,8,9,16,1,42,5,4,119,111,111,100,42,6,5,98,97,115,105,99,50,4,0,0,0,63,50,4,0,0,0,64});var plank=recipes.Items[7];
 Check(plank.Name=="plank"&&plank.Inputs.Count==2&&plank.Inputs[1].ItemId==3&&plank.Inputs[1].Count==4&&plank.Output.ItemId==9&&plank.Tags.SequenceEqual(new[]{"wood","basic"})&&plank.Weights.SequenceEqual(new[]{0.5f,2f}),"nested catalog entry");
 var recipeEvent=HitEvent.Decode(new byte[]{8,7,50,24,8,7,26,4,8,1,16,2,34,4,8,9,16,1,42,2,1,119,50,4,0,0,0,63});Check(recipeEvent.Recipe.Inputs[0].Count==2&&recipeEvent.Recipe.Output.ItemId==9&&recipeEvent.Recipe.Tags[0]=="w","event nested type");
 Check(new HitEvent().Recipe.Inputs.Count==0&&new HitEvent().Recipe.Output!=null,"nested defaults");
 var defaultsEvent=HitEvent.Decode(new byte[]{8,7,50,6,26,0,26,2,16,2});Check(defaultsEvent.Recipe.Inputs.Count==2&&defaultsEvent.Recipe.Inputs[0].Count==0&&defaultsEvent.Recipe.Inputs[1].Count==2,"default list element");
 var craftRecipe=new Recipe{Id=7,Inputs=new List<Stack>{new Stack{ItemId=1,Count=2}},Tags=new List<string>{"oak"}};
 var craft=new CraftCommand{Recipe=craftRecipe,Patch=new Patch{Chunks=new List<byte[]>{new byte[]{4}}}};Check(CraftCommand.Encode(craft).SequenceEqual(new byte[]{10,4,26,2,1,4,18,14,8,7,26,4,8,1,16,2,42,4,3,111,97,107}),"command string and bytes lists");
 var tagEvent=new HitEvent{EntityId=7,Recipe=new Recipe{Tags=new List<string>{"oak"}},Patch=new Patch{Chunks=new List<byte[]>{new byte[]{4}}}};Check(HitEvent.Encode(tagEvent).SequenceEqual(new byte[]{8,7,42,4,26,2,1,4,50,6,42,4,3,111,97,107}),"event string and bytes lists");
 Check(HitEvent.Decode(HitEvent.Encode(tagEvent)).Recipe.Tags[0]=="oak","event lists round trip");
 var yielded=new MoveCommand{EntityId=7,Blob=new byte[]{1,2},Item=new Item{Id=3},Speed=1.5f,Yield=new Stack{ItemId=4,Count=5}};Check(MoveCommand.Encode(yielded).SequenceEqual(new byte[]{8,7,18,2,1,2,26,2,8,3,37,0,0,192,63,50,4,8,4,16,5}),"command nested type");
 var blobModel=new SyncedActor(7);blobModel.ApplyState(blobs);Check(blobModel.Blob.SequenceEqual(new byte[]{1,2}),"bytes state");blobModel.ApplyDelta(blobDelta);Check(blobModel.Blob.Length==0&&blobModel.NamedBlobs["a"].SequenceEqual(new byte[]{4}),"bytes delta application");
 Console.WriteLine("generated C# codec contracts passed");
 }
}
`
