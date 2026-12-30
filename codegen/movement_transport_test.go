package codegen

import (
	"os"
	"testing"

	"github.com/demiurgos-hub/golem-engine/schema"
)

func TestMovementFingerprint(t *testing.T) {
	f := schema.SchemaFile{Entity: "Runner", Vars: map[string]schema.SchemaVarDef{"yaw": {Type: "float", Tag: 1}}}
	before := ComputeSchemaFingerprint([]schema.EntityData{schema.BuildEntityData(f, 2, nil)})
	f.MovementSample = []string{"yaw"}
	if got := ComputeSchemaFingerprint([]schema.EntityData{schema.BuildEntityData(f, 2, nil)}); got != before {
		t.Fatalf("sampling changed fingerprint: %s vs %s", before, got)
	}
}

func TestGeneratedMovementTransport(t *testing.T) {
	dir := t.TempDir()
	writeGoConsumerModule(t, dir, "movementtest")
	writeConsumerFile(t, dir, "golem.yaml", `entity_schema: schemas/entities
simulation: {dimensions: 2}
proto: {package: movementtest, out: entities.proto}
integrations:
  go-server: {out: server, package: server}
  go-client: {out: client, package: client}
`)
	writeConsumerFile(t, dir, "schemas/entities/runner.yaml", `entity: Runner
movement_sample: [yaw]
vars:
  yaw: {type: float, tag: 1}
  secret: {type: int32, visibility: owner, tag: 2}
  padding: {type: bytes, tag: 3}
`)
	if err := Bake(dir); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("testdata/movement/transport_test.go")
	if err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, "server/transport_test.go", string(src))
	runConsumer(t, dir, "go", "mod", "tidy")
	args := []string{"test", "-count=1", "-timeout=60s"}
	if os.Getenv("GOLEM_CONSUMER_RACE") == "1" {
		args = append(args, "-race")
	}
	runConsumer(t, dir, "go", append(args, "./server")...)
}
