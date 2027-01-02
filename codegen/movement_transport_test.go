package codegen

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/demiurgos-hub/golem-engine/schema"
)

func TestMovementFingerprint(t *testing.T) {
	f := schema.SchemaFile{Entity: "Runner", Vars: map[string]schema.SchemaVarDef{"yaw": {Type: "float", Tag: 1}}}
	before := ComputeSchemaFingerprint([]schema.EntityData{schema.BuildEntityData(f, 2, nil)})
	f.MovementSample = &schema.MovementSpec{Rotation: &schema.RotationSpec{Yaw: "yaw"}}
	f.MovementReplicationRate = 20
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
movement_sample: {rotation: {yaw_degrees: yaw}}
vars:
  yaw: {type: float, tag: 1}
  secret: {type: int32, visibility: owner, tag: 2}
  padding: {type: bytes, tag: 3}
`)
	writeConsumerFile(t, dir, "schemas/entities/paced.yaml", `entity: Paced
movement_sample: {rotation: {yaw_degrees: yaw}}
movement_replication_rate: 20
vars:
  yaw: {type: float, tag: 1}
  health: {type: int32, tag: 2}
  secret: {type: bytes, visibility: owner, tag: 3}
`)
	writeConsumerFile(t, dir, "schemas/entities/plain_mover.yaml", "entity: PlainMover\nmovement_sample: {}\nmovement_replication_rate: 20\nvars: {}\n")
	if err := Bake(dir); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("testdata/movement/transport_test.go")
	if err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, "server/transport_test.go", string(src))

	// Drive real Worker steps with deterministic deadlines without adding a runtime test hook.
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	runConsumer(t, dir, "go", "mod", "edit", "-replace=github.com/demiurgos-hub/golem-engine/golem/collision/cp="+filepath.ToSlash(filepath.Join(root, "golem", "collision", "cp")))
	runConsumer(t, dir, "go", "mod", "tidy")
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {
		filepath.Join(root, "golem", "movement_step_overlay.go"):           filepath.Join(root, "codegen", "testdata", "movement", "overlay", "step.go"),
		filepath.Join(root, "golem", "net", "movement_session_overlay.go"): filepath.Join(root, "golem", "testdata", "movementbench", "session.go"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, "overlay.json", string(overlay))
	args := []string{"test", "-overlay=overlay.json", "-count=1", "-timeout=60s"}
	if os.Getenv("GOLEM_CONSUMER_RACE") == "1" {
		args = append(args, "-race")
	}
	runConsumer(t, dir, "go", append(args, "./server")...)
}
