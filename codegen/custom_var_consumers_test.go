package codegen

// Contracts for entity vars that hold one custom type value, run by the
// resolution consumer tests against the generated Go server and client, JS
// and C# code. The Actor fixture holds ack (MoveAck, owner-only, proto 21),
// plan (Recipe with nested and list fields, proto 22) and origin (Stack,
// sync: once, proto 23). Every language reads and writes the same bytes.

// customVarAckDelta is ActorDelta{EntityId: 7, Revision: 1, Ack: {5, 1.5, -2}}.
const customVarAckDelta = `[]byte{8, 7, 192, 62, 1, 170, 1, 12, 8, 5, 21, 0, 0, 192, 63, 29, 0, 0, 0, 192}`

// customVarDefaultDelta sets ack back to its default at revision 2: the
// field is present with an empty message.
const customVarDefaultDelta = `[]byte{8, 7, 192, 62, 2, 170, 1, 0}`

// customVarDefaultItemDelta is ActorDelta{EntityId: 7, Revision: 1, Items:
// []Item{{}}}: the all-default element is written as the default-element
// marker (field 19000 = 0), not as the empty entry that clears the list
// (82 0, as for Items: []Item{}).
const customVarDefaultItemDelta = `[]byte{8, 7, 192, 62, 1, 82, 4, 192, 163, 9, 0}`

// customVarPlanState is ActorState{EntityId: 7, Plan: customVarPlan}.
const customVarPlanState = `[]byte{8, 7, 178, 1, 24, 8, 4, 26, 4, 8, 1, 16, 2, 34, 4, 8, 3, 16, 1, 42, 2, 1, 97, 50, 4, 0, 0, 0, 63}`

const goCustomVarServerContract = `package generated

import (
	"bytes"
	"math"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/registry"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func customVarPlan() Recipe {
	return Recipe{Id: 4, Inputs: []Stack{{ItemId: 1, Count: 2}}, Output: Stack{ItemId: 3, Count: 1}, Tags: []string{"a"}, Weights: []float32{0.5}}
}

func TestCustomVarChangesByValue(t *testing.T) {
	a := &SyncedActor{entityID: 7}
	a.SetAck(MoveAck{})
	a.SetPlan(Recipe{Inputs: []Stack{}, Tags: []string{}})
	if a.FlushDelta() != nil || a.revision != 0 {
		t.Fatal("setting the default value marked the entity dirty")
	}
	ack := MoveAck{InputSeq: 5, X: 1.5, Y: -2}
	a.SetAck(ack)
	d := a.FlushDelta()
	if d == nil || d.Ack == nil || *d.Ack != ack || d.Plan != nil {
		t.Fatalf("ack delta: %+v", d)
	}
	if got := d.Marshal(); !bytes.Equal(got, ` + customVarAckDelta + `) {
		t.Fatalf("ack delta bytes: %v", got)
	}
	a.SetAck(ack)
	if a.FlushDelta() != nil || a.revision != 1 {
		t.Fatal("an equal ack marked the entity dirty")
	}

	a.SetPlan(customVarPlan())
	if d := a.FlushDelta(); d == nil || d.Plan == nil {
		t.Fatal("plan change not flushed")
	}
	a.SetPlan(customVarPlan()) // equal, in new slices
	if a.FlushDelta() != nil {
		t.Fatal("an equal plan marked the entity dirty")
	}
	changes := map[string]func(*Recipe){
		"scalar":       func(r *Recipe) { r.Id = 5 },
		"nested":       func(r *Recipe) { r.Output.Count = 2 },
		"list element": func(r *Recipe) { r.Inputs[0].Count = 9 },
		"string list":  func(r *Recipe) { r.Tags[0] = "b" },
		"list length":  func(r *Recipe) { r.Weights = append(r.Weights, 1) },
		"emptied list": func(r *Recipe) { r.Inputs = nil },
	}
	for name, change := range changes {
		r := customVarPlan()
		change(&r)
		a.SetPlan(r)
		if d := a.FlushDelta(); d == nil || d.Plan == nil {
			t.Fatalf("%s change not flushed", name)
		}
		a.SetPlan(customVarPlan())
		a.FlushDelta()
	}

	// Back to the default: the delta still carries ack, as an empty message.
	a.SetAck(MoveAck{})
	d = a.FlushDelta()
	if d == nil || d.Ack == nil || *d.Ack != (MoveAck{}) {
		t.Fatalf("default delta: %+v", d)
	}
	var back ActorDelta
	if err := back.Unmarshal(d.Marshal()); err != nil || back.Ack == nil || *back.Ack != (MoveAck{}) {
		t.Fatalf("decoded default delta: %+v, %v", back, err)
	}
	if got := (&ActorDelta{EntityId: 7, Revision: 2, Ack: &MoveAck{}}).Marshal(); !bytes.Equal(got, ` + customVarDefaultDelta + `) {
		t.Fatalf("default delta bytes: %v", got)
	}
	if got := (&ActorState{EntityId: 7, Plan: customVarPlan()}).Marshal(); !bytes.Equal(got, ` + customVarPlanState + `) {
		t.Fatalf("plan state bytes: %v", got)
	}
}

// Assigning NaN again, alone or in a list, is no change; leaving NaN is.
func TestCustomVarNaNEqualsNaN(t *testing.T) {
	a := &SyncedActor{entityID: 7}
	a.SetAck(MoveAck{X: float32(math.NaN())})
	a.FlushDelta()
	a.SetAck(MoveAck{X: float32(math.NaN())})
	if a.FlushDelta() != nil {
		t.Fatal("assigning NaN again marked ack dirty")
	}
	a.SetPlan(Recipe{Weights: []float32{float32(math.NaN()), 1}})
	a.FlushDelta()
	a.SetPlan(Recipe{Weights: []float32{float32(math.NaN()), 1}})
	if a.FlushDelta() != nil {
		t.Fatal("assigning a NaN list element again marked plan dirty")
	}
	a.SetAck(MoveAck{X: 1})
	a.SetPlan(Recipe{Weights: []float32{2, 1}})
	if d := a.FlushDelta(); d == nil || d.Ack == nil || d.Plan == nil {
		t.Fatalf("replacing NaN with a number: %+v", d)
	}
}

// A delta list holding one all-default element keeps it; an emptied list
// still clears.
func TestDeltaKeepsDefaultElement(t *testing.T) {
	d := &ActorDelta{EntityId: 7, Revision: 1, Items: []Item{{}}}
	if got := d.Marshal(); !bytes.Equal(got, ` + customVarDefaultItemDelta + `) {
		t.Fatalf("default element delta bytes: %v", got)
	}
	var back ActorDelta
	if err := back.Unmarshal(d.Marshal()); err != nil || len(back.Items) != 1 || back.Items[0] != (Item{}) {
		t.Fatalf("decoded %+v, %v", back.Items, err)
	}
	var cleared ActorDelta
	if err := cleared.Unmarshal((&ActorDelta{EntityId: 7, Items: []Item{}}).Marshal()); err != nil || cleared.Items == nil || len(cleared.Items) != 0 {
		t.Fatalf("cleared %+v, %v", cleared.Items, err)
	}
}

func decodeActorState(t *testing.T, raw []byte) *ActorState {
	t.Helper()
	var u EntityUpdate
	if err := u.Unmarshal(raw); err != nil {
		t.Fatal(err)
	}
	p, ok := u.Payload.(*EntityUpdate_ActorState)
	if !ok {
		t.Fatalf("payload %T", u.Payload)
	}
	return p.ActorState
}

func TestCustomVarOwnerRedactionAndSnapshot(t *testing.T) {
	a := &SyncedActor{entityID: 7, origin: Stack{ItemId: 9, Count: 2}}
	a.SetAck(MoveAck{InputSeq: 3, X: 1})
	a.SetPlan(customVarPlan())
	full, err := a.FullUpdate()
	if err != nil {
		t.Fatal(err)
	}
	public, err := a.PublicFullUpdate()
	if err != nil {
		t.Fatal(err)
	}
	if st := decodeActorState(t, public); st.Ack != (MoveAck{}) || st.Plan.Id != 4 || st.Origin.ItemId != 9 {
		t.Fatalf("public state: %+v", st)
	}
	if st := decodeActorState(t, full); st.Ack.InputSeq != 3 || st.Plan.Output.ItemId != 3 || st.Origin.Count != 2 {
		t.Fatalf("full state: %+v", st)
	}
	if a.PublicReplicationMask(actorFieldAck) != 0 || a.PublicReplicationMask(actorFieldPlan) == 0 {
		t.Fatal("owner-only mask")
	}

	// RestoreEntity's path: a snapshot record decoded and applied.
	data, err := snapshot.CaptureSpaced([]registry.SpacedEntity{{Entity: a}}, "fp")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := snapshot.Decode(data, "fp")
	if err != nil || len(recs) != 1 {
		t.Fatal(err)
	}
	r := &SyncedActor{}
	r.ApplyState(decodeActorState(t, recs[0].StateData))
	plan, restored := a.Plan(), r.Plan()
	if r.Ack() != a.Ack() || !restored.golemEqual(&plan) || r.Origin() != a.Origin() || r.revision != a.revision || r.EntityID() != 7 {
		t.Fatalf("restored %+v %+v %+v", r.Ack(), restored, r.Origin())
	}
}
`

const goCustomVarClientContract = `package generated

import "testing"

func TestCustomVarClient(t *testing.T) {
	var d ActorDelta
	if err := d.Unmarshal(` + customVarAckDelta + `); err != nil {
		t.Fatal(err)
	}
	s := NewSyncedActor(7)
	s.ApplyState(&ActorState{EntityId: 7, Origin: Stack{ItemId: 9}})
	s.ApplyDelta(&d)
	if s.Ack() != (MoveAck{InputSeq: 5, X: 1.5, Y: -2}) || s.Origin().ItemId != 9 || s.Revision() != 1 {
		t.Fatalf("after delta: %+v %+v", s.Ack(), s.Origin())
	}
	var zero ActorDelta
	if err := zero.Unmarshal(` + customVarDefaultDelta + `); err != nil {
		t.Fatal(err)
	}
	s.ApplyDelta(&zero)
	if s.Ack() != (MoveAck{}) {
		t.Fatalf("default delta left %+v", s.Ack())
	}
	var items ActorDelta
	if err := items.Unmarshal(` + customVarDefaultItemDelta + `); err != nil {
		t.Fatal(err)
	}
	s.ApplyDelta(&items)
	if len(s.Items()) != 1 || s.Items()[0] != (Item{}) {
		t.Fatalf("default element delta left items %+v", s.Items())
	}
	var st ActorState
	if err := st.Unmarshal(` + customVarPlanState + `); err != nil {
		t.Fatal(err)
	}
	s.ApplyState(&st)
	if p := s.Plan(); p.Id != 4 || len(p.Inputs) != 1 || p.Inputs[0].Count != 2 || p.Output.ItemId != 3 || len(p.Tags) != 1 || p.Tags[0] != "a" || len(p.Weights) != 1 || p.Weights[0] != 0.5 {
		t.Fatalf("plan state: %+v", p)
	}
}
`

func jsBytes(goBytes string) string {
	return "[" + goBytes[len("[]byte{"):len(goBytes)-1] + "]"
}

var jsCustomVarContract = `import assert from 'node:assert/strict';
import {ActorState,ActorDelta} from './out/entities_pb.js';
import {SyncedActor} from './out/ActorSynced.js';
const ackDelta=` + jsBytes(customVarAckDelta) + `;
const d=ActorDelta.decode(Uint8Array.from(ackDelta));
assert.deepEqual(d.ack,{inputSeq:5,x:1.5,y:-2});assert.equal(d.plan,undefined);
assert.deepEqual([...ActorDelta.encode(Object.assign(new ActorDelta(),{entityId:7,revision:1,ack:{inputSeq:5,x:1.5,y:-2}}))],ackDelta);
const defaultDelta=` + jsBytes(customVarDefaultDelta) + `;
assert.deepEqual([...ActorDelta.encode(Object.assign(new ActorDelta(),{entityId:7,revision:2,ack:{inputSeq:0,x:0,y:0}}))],defaultDelta);
assert.deepEqual(ActorDelta.decode(Uint8Array.from(defaultDelta)).ack,{inputSeq:0,x:0,y:0});
const plan={id:4,name:'',inputs:[{itemId:1,count:2}],output:{itemId:3,count:1},tags:['a'],weights:[0.5]};
const planState=` + jsBytes(customVarPlanState) + `;
assert.deepEqual([...ActorState.encode(Object.assign(new ActorState(),{entityId:7,plan}))],planState);
assert.deepEqual(ActorState.decode(Uint8Array.from(planState)).plan,plan);
assert.deepEqual(new ActorState().ack,{inputSeq:0,x:0,y:0});
const model=new SyncedActor(7);
model.applyState(Object.assign(ActorState.decode(Uint8Array.from(planState)),{origin:{itemId:9,count:0}}));
model.applyDelta(d);
assert.deepEqual(model.ack,{inputSeq:5,x:1.5,y:-2});assert.deepEqual(model.plan,plan);assert.equal(model.origin.itemId,9);
model.applyDelta(ActorDelta.decode(Uint8Array.from(defaultDelta)));
assert.deepEqual(model.ack,{inputSeq:0,x:0,y:0});assert.deepEqual(model.plan,plan);
const itemDelta=` + jsBytes(customVarDefaultItemDelta) + `;
assert.deepEqual([...ActorDelta.encode(Object.assign(new ActorDelta(),{entityId:7,revision:1,items:[{id:0,label:'',value:0}]}))],itemDelta);
assert.deepEqual(ActorDelta.decode(Uint8Array.from(itemDelta)).items,[{id:0,label:'',value:0}]);
assert.deepEqual(ActorDelta.decode(ActorDelta.encode(Object.assign(new ActorDelta(),{entityId:7,items:[]}))).items,[]);
`

func csBytes(goBytes string) string {
	return "new byte[]{" + goBytes[len("[]byte{"):]
}

var csCustomVarContract = `using System;using System.Linq;using System.Collections.Generic;using Generated;
static class CustomVarContract {
 static void Check(bool condition,string message){if(!condition)throw new Exception(message);}
 public static void Run(){
  var ackDelta=` + csBytes(customVarAckDelta) + `;
  var d=ActorDelta.Decode(ackDelta);
  Check(d.Ack!=null&&d.Ack.InputSeq==5&&d.Ack.X==1.5f&&d.Ack.Y==-2f&&d.Plan==null,"custom delta decode");
  Check(ActorDelta.Encode(new ActorDelta{EntityId=7,Revision=1,Ack=new MoveAck{InputSeq=5,X=1.5f,Y=-2f}}).SequenceEqual(ackDelta),"custom delta encode");
  var defaultDelta=` + csBytes(customVarDefaultDelta) + `;
  Check(ActorDelta.Encode(new ActorDelta{EntityId=7,Revision=2,Ack=new MoveAck()}).SequenceEqual(defaultDelta),"default delta encode");
  var zero=ActorDelta.Decode(defaultDelta);Check(zero.Ack!=null&&zero.Ack.InputSeq==0,"default delta decode");
  var planState=` + csBytes(customVarPlanState) + `;
  var plan=new Recipe{Id=4,Inputs={new Stack{ItemId=1,Count=2}},Output=new Stack{ItemId=3,Count=1},Tags={"a"},Weights={0.5f}};
  Check(ActorState.Encode(new ActorState{EntityId=7,Plan=plan}).SequenceEqual(planState),"plan state encode");
  var st=ActorState.Decode(planState);
  Check(st.Plan.Id==4&&st.Plan.Inputs.Count==1&&st.Plan.Inputs[0].Count==2&&st.Plan.Output.ItemId==3&&st.Plan.Tags[0]=="a"&&st.Plan.Weights[0]==0.5f,"plan state decode");
  Check(ActorState.Encode(new ActorState()).Length==0&&new ActorState().Ack!=null,"default state");
  var model=new SyncedActor(7);st.Origin=new Stack{ItemId=9};model.ApplyState(st);model.ApplyDelta(d);
  Check(model.Ack.InputSeq==5&&model.Origin.ItemId==9&&model.Plan.Id==4,"model delta");
  model.ApplyDelta(zero);Check(model.Ack.InputSeq==0&&model.Plan.Id==4,"model default delta");
  var itemDelta=` + csBytes(customVarDefaultItemDelta) + `;
  Check(ActorDelta.Encode(new ActorDelta{EntityId=7,Revision=1,Items=new List<Item>{new Item()}}).SequenceEqual(itemDelta),"default element delta encode");
  var items=ActorDelta.Decode(itemDelta);Check(items.Items!=null&&items.Items.Count==1&&items.Items[0].Id==0,"default element delta decode");
  var cleared=ActorDelta.Decode(ActorDelta.Encode(new ActorDelta{EntityId=7,Items=new List<Item>()}));Check(cleared.Items!=null&&cleared.Items.Count==0,"cleared list");
 }
}
`

// goInspectorFixtureContract bakes the inspector's wire fixture with the
// generated server code: an Actor state whose lists hold default (empty)
// custom elements beside others, at the top level and inside nested
// messages, and the generated inspector schema. golem-inspector decodes the
// same files; GOLEM_UPDATE_INSPECTOR_FIXTURES=1 rewrites them.
const goInspectorFixtureContract = `package generated

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/inspector/wire"
)

func TestInspectorFixture(t *testing.T) {
	state := &ActorState{
		EntityId: 7,
		Items:    []Item{{}, {Id: 2}},
		Recipes:  []Recipe{{Id: 1, Inputs: []Stack{{}, {Count: 2}}}, {Id: 2, Inputs: []Stack{{}}}},
	}
	files := map[string][]byte{
		"baked_register.bin":    wire.Encode(&wire.Register{TargetID: "baked", Epoch: 1, Schema: InspectorSchema()}),
		"baked_actor_state.bin": state.Marshal(),
	}
	for name, data := range files {
		path := filepath.Join("FIXTURE_DIR", name)
		if os.Getenv("GOLEM_UPDATE_INSPECTOR_FIXTURES") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		golden, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(golden, data) {
			t.Errorf("%s changed: rerun with GOLEM_UPDATE_INSPECTOR_FIXTURES=1", name)
		}
	}
}
`
