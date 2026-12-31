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
	f.MovementSample = []string{"yaw"}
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
movement_sample: [yaw]
vars:
  yaw: {type: float, tag: 1}
  secret: {type: int32, visibility: owner, tag: 2}
  padding: {type: bytes, tag: 3}
`)
	writeConsumerFile(t, dir, "schemas/entities/paced.yaml", `entity: Paced
movement_sample: [yaw]
movement_replication_rate: 20
vars:
  yaw: {type: float, tag: 1}
  health: {type: int32, tag: 2}
  secret: {type: bytes, visibility: owner, tag: 3}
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
	// Drive real Worker steps with deterministic deadlines without adding a runtime test hook.
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, "step.go", `package golem
import (
 "time"
 golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
 "github.com/demiurgos-hub/golem-engine/golem/registry"
)

// MovementTestClock advances just the two clocks for registry tests.
func (s *Server) MovementTestClock(tick uint64) *registry.Registry {
 s.tick=tick
 s.replicationTick.Store(tick)
 s.beginServerTick()
 return s.reg
}

// MovementTestRetry builds an early recovery frame for a single recipient.
func (s *Server) MovementTestRetry(e Entity, mask uint64) ([]byte,error) {
 f,_,err:=s.eventualFrameForEntity(e,eventualStateChange{id:e.EntityID(),mask:mask,retry:true})
 return f.datagram,err
}

// MovementTestPeer uses the benchmark's synchronous WebTransport queue.
func (s *Server) MovementTestPeer(id int64) *Session {
 p:=s.listener.MovementBenchPeer(id,true)
 s.AssignFOI(id,3,16,2)
 return p
}

// MovementTestFlush runs the real compact pass, leaving delivery under test control.
func (s *Server) MovementTestFlush() error {
 s.movementBatch=s.MovementTick()
 return s.runInterestTick()
}

// MovementTestDrain consumes the queues without sending receipts.
func (s *Server) MovementTestDrain(p *Session) (packets, stream int, marker bool, token uint64) {
 packets,_,stream,marker=p.MovementBenchDrainAll(func(t uint64){token=t},defaultRefreshMarker)
 return
}

// MovementTestAck simulates a delayed stream receipt or a lost datagram.
func (s *Server) MovementTestAck(id int64, lost uint64) {
 if lost==0 {s.applySpaceAck(id,0);return}
 s.eventualTracker(id).applySingleFeedback(golemnet.EventualStateDelivery{Token:lost},s.reg,nil,nil)
}

// MovementTestTraffic measures per-recipient packet payloads.
func (s *Server) MovementTestTraffic(p *Session) (packets,size int,marker bool,token uint64) {
 packets,size,_,marker=p.MovementBenchDrainAll(func(t uint64){token=t},defaultRefreshMarker)
 return
}

// MovementTestDelivered retires a delivered token for just one client.
func (s *Server) MovementTestDelivered(id int64, token uint64) {
 s.eventualTracker(id).applySingleFeedback(golemnet.EventualStateDelivery{Token:token,Delivered:true},s.reg,nil,nil)
}

// MovementTestReplica reports the last delta selected for the local audience.
func (w *Worker) MovementTestReplica(id int64) (uint64,bool,[]byte) {
 r:=w.replicas[id]
 return r.sample.clientSequence,r.incremental,r.sample.State
}

// MovementTestStep simulates a scheduled step, with a possibly newer shared wire clock.
func (w *Worker) MovementTestStep(step, wire uint64) error {
	parent := w.gateway.root
	parent.tick = wire
	parent.beginServerTick()
	w.movementStep.Store(step)
	w.movementEpoch = time.Now().Add(-time.Duration(wire-1)*(time.Second/60))
	return w.step(1.0/60, time.Second/60)
}
`)
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {
		filepath.Join(root, "golem", "movement_step_overlay.go"):           filepath.Join(dir, "step.go"),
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
