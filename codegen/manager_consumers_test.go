package codegen

// These contracts execute generated managers with real codecs and runtime
// interfaces. Language-specific callback and decoding behavior stays explicit.
const goManagerContract = `package generated
import("testing";"reflect"; "github.com/demiurgos-hub/golem-engine/golem-go-client/pb")
type observed struct {sample,batch,mask uint64; baseline bool}
func observe(f MovementFrame) observed {return observed{f.SampleTick,f.BatchTick,f.ChangedMask,f.Baseline}}
type hookedActor struct { *SyncedActor; remove func() }
func (a *hookedActor) OnSpawn() {}
func (a *hookedActor) OnRemove() { a.remove() }
func TestMovementWithoutStreamMask(t *testing.T) {
 m:=NewEntityManager()
 m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:&ActorState{EntityId:7,Revision:1,PosX:9}}})
 var seen []observed
 m.OnMovementFrame(func(e SyncedEntity,u MovementFrame){
  if e.(*SyncedActor).PosX()!=0 { t.Fatal("pose was not applied") }
  seen=append(seen,observe(u))
 })
 for _,tick:=range []uint64{0,15} {
  for _,body:=range [][]byte{{8,7,21,0,0,0,0,192,62,2},{8,7,32,0,192,62,2}} {
   var d ActorDelta
   if err:=d.Unmarshal(body); err!=nil { t.Fatal(err) }
   m.ApplyTimedUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorDelta{ActorDelta:&d},MovementTick:tick},16)
  }
 }
 if !reflect.DeepEqual(seen,[]observed{{0,16,1,true},{15,16,1,false}}){t.Fatal(seen)}
}
func TestMovementResetIdentity(t *testing.T) {
 m:=NewEntityManager()
 var ticks []uint64
 m.OnMovementFrame(func(_ SyncedEntity,u MovementFrame){ticks=append(ticks,u.SampleTick)})
 var decoded EntityUpdate
 send:=func(rev,reset uint64){
  want:=&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:&ActorState{EntityId:7,Revision:rev}},MovementTick:10,MovementReset:reset}
  if err:=decoded.Unmarshal(want.Marshal());err!=nil || decoded.MovementReset!=reset {t.Fatal(err,decoded)}
  m.ApplyTimedUpdate(&decoded,11)
 }
 const r=1<<63
 send(1,0);send(2,r);send(2,r);send(1,0);send(3,r);send(4,r+1)
 m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_EntityRemoved{EntityRemoved:&EntityRemoved{EntityId:7,Revision:4}}})
 send(5,r+1);m.Clear();send(1,0);send(2,r+1)
 if !reflect.DeepEqual(ticks,[]uint64{10,0,10,10,0,10,10,0}) { t.Fatal(ticks) }
}
func TestMovementReplay(t *testing.T) {
 m:=NewEntityManager()
 var seen []observed
 m.OnMovementFrame(func(_ SyncedEntity,u MovementFrame){seen=append(seen,observe(u))})
 m.ApplyTimedCompactUpdate([]byte{7,2,1,21,0,0,128,63},12,11)
 m.ApplyTimedUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:&ActorState{EntityId:7,Revision:1}},MovementTick:8},10)
 m.ApplyTimedCompactUpdate([]byte{7,1,1},13,12)
 if !reflect.DeepEqual(seen,[]observed{{8,10,0,true},{11,12,1,false}}){t.Fatal(seen)}
 m.ApplyCompactUpdate([]byte{7,3,1})
 m.ApplyCompactUpdate([]byte{7,4,4})
 m.ApplyTimedCompactUpdate([]byte{7,5,1},0,0)
 m.ApplyTimedUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorDelta{ActorDelta:&ActorDelta{EntityId:7,Revision:6}},MovementTick:15,MovementMask:1},16)
 if !reflect.DeepEqual(seen[2:],[]observed{{0,0,1,true},{0,0,1,true},{15,16,1,false}}){t.Fatal(seen)}
 m.OnUpdate(func(SyncedEntity){t.Fatal("update after clear")})
 m.OnMovementFrame(func(SyncedEntity,MovementFrame){m.Clear()})
 m.ApplyCompactUpdate([]byte{7,7,1})
 if m.Get(7)!=nil {t.Fatal("clear skipped")}
 m.ApplyTimedCompactUpdate([]byte{7,9,1},10,9)
 m.ApplyTimedCompactUpdate([]byte{7,10,1},11,10)
 m.OnMovementFrame(func(_ SyncedEntity,u MovementFrame){
  if u.SampleTick==9 {m.Clear()}
  if u.SampleTick==10 {t.Fatal("replayed after clear")}
 })
 m.ApplyTimedUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:&ActorState{EntityId:7,Revision:8}},MovementTick:8},10)
 if m.Get(7)!=nil {t.Fatal("replay did not clear")}
}
func TestManagerLifecycle(t *testing.T) {
 m:=NewEntityManager(); var order []string
 m.RegisterActor(func(id int64) ActorClientEntity { return &hookedActor{NewSyncedActor(id),func(){if m.Get(id)!=nil {t.Fatal("membership during lifecycle")}; order=append(order,"hook")}} })
 m.OnRemove(func(id int64){if m.Get(id)!=nil {t.Fatal("membership during notification")};order=append(order,"listener")})
 state:=func(id int64,rev uint64){m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:&ActorState{EntityId:id,Revision:rev,Items:[]Item{{Id:1}}}}})}
 remove:=func(id int64,rev uint64){m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_EntityRemoved{EntityRemoved:&EntityRemoved{EntityId:id,Revision:rev}}})}
 state(7,5);remove(7,4);if m.Get(7)==nil {t.Fatal("stale removal")};remove(7,5)
 if !reflect.DeepEqual(order,[]string{"hook","listener"}) {t.Fatal(order)}
 remove(7,8);state(7,7);if m.Get(7)!=nil||len(order)!=2 {t.Fatal("tombstone")};state(7,8)
 updates:=0;m.OnUpdate(func(SyncedEntity){updates++})
 m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorDelta{ActorDelta:&ActorDelta{EntityId:7,Revision:9}}});if len(m.Get(7).(*hookedActor).Items())!=1 {t.Fatal("absent collection")}
 compact:=func(id int64,rev,mask uint64,body []byte){m.ApplyCompactUpdate((&pb.Writer{}).Int64(id).Uint64(rev).Uint64(mask).Raw(body).Finish())}
 compact(7,10,1,(&ActorDelta{EntityId:99,Revision:99,Items:[]Item{}}).Marshal())
 if updates!=2||m.Get(7).(*hookedActor).Revision()!=10||len(m.Get(7).(*hookedActor).Items())!=0 {t.Fatal("compact parity/header/presence")}
 compact(7,9,1,nil);compact(7,11,0,nil);compact(99,11,1,nil);compact(7,11,1,[]byte{0x12,0xff})
 if updates!=2 {t.Fatal("invalid compact notified")}
 compact(7,10,1,nil);if updates!=3 {t.Fatal("equal revision")}
 // The nested clear removes the other snapshotted entity; the outer clear
 // must look it up again, not replay a captured object or callback.
 state(8,10);m.OnRemove(func(int64){order=append(order,"listener");m.Clear()});order=nil;m.Clear()
 if len(order)!=4||len(m.All())!=0 {t.Fatal("reentrant clear",order)}
 state(7,0);if m.Get(7)==nil {t.Fatal("clear did not reset revisions")}
 m.RegisterActor(func(id int64) ActorClientEntity{return &hookedActor{NewSyncedActor(id),func(){panic("hook")}}})
 m.Clear();state(7,20);called:=false;m.OnRemove(func(int64){called=true})
 func(){defer func(){if recover()==nil {t.Fatal("missing panic")}}();m.Clear()}()
 if called||m.Get(7)!=nil {t.Fatal("throw ordering")};state(7,19);if m.Get(7)!=nil {t.Fatal("throw reset tombstone")}
}
// A compact datagram record can overtake the stream spawn of its entity.
func TestManagerHoldsCompactBeforeSpawn(t *testing.T) {
 m:=NewEntityManager();updates:=0;m.OnUpdate(func(SyncedEntity){updates++})
 state:=func(id int64,rev uint64){m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:&ActorState{EntityId:id,Revision:rev,Items:[]Item{{Id:1}}}}})}
 compact:=func(id int64,rev uint64,items []Item){m.ApplyCompactUpdate((&pb.Writer{}).Int64(id).Uint64(rev).Uint64(1).Raw((&ActorDelta{Items:items}).Marshal()).Finish())}
 compact(5,4,[]Item{});compact(5,6,[]Item{{Id:1},{Id:2}})
 if m.Get(5)!=nil {t.Fatal("held record created an entity")}
 state(5,5);a:=m.Get(5).(*SyncedActor)
 if a.Revision()!=6||len(a.Items())!=2||updates!=1 {t.Fatal("held records not replayed",a.Revision(),a.Items(),updates)}
 compact(6,4,[]Item{{Id:1},{Id:2}});m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_EntityRemoved{EntityRemoved:&EntityRemoved{EntityId:6,Revision:4}}})
 state(6,4);if len(m.Get(6).(*SyncedActor).Items())!=1 {t.Fatal("removal kept held records")}
 for i:=0;i<300;i++ {compact(int64(1000+i),1,nil)}
 if m.heldCount!=256||len(m.heldCompact)!=256 {t.Fatal("held records unbounded",m.heldCount)}
 m.Clear();if m.heldCount!=0||len(m.heldCompact)!=0 {t.Fatal("clear kept held records")}
}
// A re-held entity is the newest in the eviction order: replay and removal
// forget its earlier place, and each eviction asks for a resync.
func TestManagerEvictsOldestHeldEntityAndRequestsResync(t *testing.T) {
 m:=NewEntityManager();var resyncs []int64;m.OnResyncNeeded(func(id int64){resyncs=append(resyncs,id)})
 state:=func(id int64,rev uint64){m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:&ActorState{EntityId:id,Revision:rev,Items:[]Item{{Id:1}}}}})}
 compact:=func(id int64,rev uint64,items []Item){m.ApplyCompactUpdate((&pb.Writer{}).Int64(id).Uint64(rev).Uint64(1).Raw((&ActorDelta{Items:items}).Marshal()).Finish())}
 compact(1000,1,nil);compact(5,1,nil);state(5,2)
 for i:=int64(1);i<100;i++ {compact(1000+i,1,nil)}
 m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_EntityRemoved{EntityRemoved:&EntityRemoved{EntityId:5,Revision:3}}})
 compact(5,4,[]Item{{Id:1},{Id:2},{Id:3}})
 for i:=int64(100);i<255;i++ {compact(1000+i,1,nil)}
 if m.heldCount!=256||len(resyncs)!=0 {t.Fatal("held before the cap",m.heldCount,resyncs)}
 for i:=int64(0);i<10;i++ {compact(2000+i,1,nil)}
 if m.heldCount!=256||len(m.heldOrder)!=256||len(resyncs)!=10||resyncs[0]!=1000||resyncs[1]!=1001||resyncs[9]!=1009 {t.Fatal("eviction order",resyncs)}
 if len(m.heldCompact[5])!=1 {t.Fatal("evicted the newest held entity")}
 state(5,3);if a:=m.Get(5).(*SyncedActor);a.Revision()!=4||len(a.Items())!=3 {t.Fatal("re-held record not replayed")}
}
// A callback that clears the manager stops the held-record replay.
func TestManagerClearInCallbackStopsReplay(t *testing.T) {
 for _,inSpawn:=range []bool{false,true} {
  m:=NewEntityManager();updates:=0
  state:=func(id int64,rev uint64){m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:&ActorState{EntityId:id,Revision:rev}}})}
  compact:=func(id int64,rev uint64){m.ApplyCompactUpdate((&pb.Writer{}).Int64(id).Uint64(rev).Uint64(1).Raw((&ActorDelta{Items:[]Item{}}).Marshal()).Finish())}
  compact(7,2);compact(7,3);compact(7,4)
  if inSpawn {m.OnSpawn(func(SyncedEntity){m.Clear()})}
  m.OnUpdate(func(SyncedEntity){updates++;m.Clear()})
  state(7,1)
  want:=1;if inSpawn {want=0}
  if updates!=want||m.Get(7)!=nil||m.heldCount!=0||len(m.heldCompact)!=0||len(m.heldOrder)!=0 {t.Fatal("replay continued after Clear",inSpawn,updates,m.heldCount)}
 }
}
// A recovery full state rejected as stale requests the resync again, at most
// three times; a full state at least as new as the evicted records, a removal
// and Clear forget the request.
func TestManagerRetriesStaleResyncFullState(t *testing.T) {
 var m *EntityManager;var resyncs []int64;var filler int64
 reset:=func(){m=NewEntityManager();resyncs=nil;filler=100000;m.OnResyncNeeded(func(id int64){resyncs=append(resyncs,id)})}
 state:=func(id int64,rev uint64){m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_ActorState{ActorState:&ActorState{EntityId:id,Revision:rev}}})}
 compact:=func(id int64,rev uint64){m.ApplyCompactUpdate((&pb.Writer{}).Int64(id).Uint64(rev).Uint64(1).Raw((&ActorDelta{Items:[]Item{}}).Marshal()).Finish())}
 evict:=func(id int64,revs ...uint64){for _,r:=range revs {compact(id,r)};for len(resyncs)==0 {filler++;compact(filler,1)};if !reflect.DeepEqual(resyncs,[]int64{id}) {t.Fatal("eviction",resyncs)}}
 // The older spawn applies without settling the resync; a newer datagram then
 // overtakes every recovery full state.
 reset();evict(1,5,6);state(1,4);compact(1,8)
 for i:=0;i<5;i++ {state(1,7)}
 if !reflect.DeepEqual(resyncs,[]int64{1,1,1,1})||len(m.pendingResync)!=0 {t.Fatal("stale retries",resyncs,m.pendingResync)}
 reset();evict(2,5);state(2,5);state(2,4);if len(resyncs)!=1 {t.Fatal("an applied full state kept the resync",resyncs)}
 reset();evict(3,5);m.ApplyEntityUpdate(&EntityUpdate{Payload:&EntityUpdate_EntityRemoved{EntityRemoved:&EntityRemoved{EntityId:3,Revision:6}}});state(3,5)
 if len(resyncs)!=1 {t.Fatal("a removal kept the resync",resyncs)}
 reset();evict(4,5);m.Clear();if len(m.pendingResync)!=0 {t.Fatal("Clear kept the resync")}
}
`

// The generated server bumps an entity's revision on an owner change, so the
// public full state of a revoke (with a move on the same tick) outranks a late
// owner-view datagram record and the generated client manager rejects it.
const goOwnerRevisionContract = `package generated
import("testing";golem "github.com/demiurgos-hub/golem-engine/golem";srv "resolutionconsumer/server")
func TestOwnerRevokeRejectsLateOwnerRecord(t *testing.T) {
 s:=golem.NewServer(golem.ServerConfig{});a:=&srv.SyncedActor{}
 if err:=s.CreateEntity(a,7);err!=nil {t.Fatal(err)}
 a.SetSecret("private");a.SetHealth(3)
 m:=NewEntityManager()
 apply:=func(raw []byte,err error){if err!=nil {t.Fatal(err)};var u EntityUpdate;if err:=u.Unmarshal(raw);err!=nil {t.Fatal(err)};m.ApplyEntityUpdate(&u)}
 apply(a.FullUpdate())
 a.FlushDelta();late,err:=a.MarshalCompactDeltaMask(a.LastFlushMask());if err!=nil {t.Fatal(err)}
 rev:=a.StateRevision()
 if !s.SetOwner(a.EntityID(),0) {t.Fatal("SetOwner")}
 if a.StateRevision()!=rev+1||a.FlushDelta()!=nil {t.Fatal("owner change must bump the revision without dirty fields",a.StateRevision(),rev)}
 if err:=s.SetEntitySpace(a.EntityID(),2);err!=nil {t.Fatal(err)}
 if !s.SetOwner(a.EntityID(),0)||a.StateRevision()!=rev+1 {t.Fatal("unchanged owner bumped the revision")}
 apply(a.PublicFullUpdate())
 m.ApplyCompactUpdate(late)
 if got:=m.Get(a.EntityID()).(*SyncedActor);got.Secret()!=""||got.Health()!=3||got.Revision()!=rev+1 {t.Fatalf("late owner record applied: %q %d %d",got.Secret(),got.Health(),got.Revision())}
}
`

const jsManagerContract = `import assert from 'node:assert/strict';
import { EntityManager } from './out/EntityManager.js';
import { SyncedActor } from './out/ActorSynced.js';
import { ActorState, ActorDelta, EntityUpdate } from './out/entities_pb.js';
import { PbWriter } from 'golem-engine';
for (const kind of ["heading","angles","orientation"]) {
 const m = new EntityManager(), calls = [];
 m.onMovementFrame((e,f)=>calls.push(f));
 const q = kind === "orientation";
 const state = {entityId:7,revision:1,posX:1,posY:2,rx:0,ry:q?2:90,rz:0,rw:q?2:0,moving:false};
 // Field 1 in the compact body is a four-tick lag for position. Replay it after spawn.
 m.applyTimedCompactUpdate(Uint8Array.of(7,2,9,8,8),16,14);
 m.applyTimedUpdate({[kind+"State"]:state,movementTick:10},11);
 m.applyTimedCompactUpdate(Uint8Array.of(7,3,64),17,17);
 assert.equal(calls.length,3);
 assert.deepEqual(calls.map(f=>[f.hasPosition,f.hasRotation]),[[true,true],[true,true],[false,false]]);
 assert.equal(calls[1].positionTick,10);
 assert.equal(calls[1].rotationTick,14);
 assert.equal(calls[1].pose.x,1);
 assert.ok(Math.abs(calls[1].pose.qy-Math.SQRT1_2)<1e-10);
 assert.ok(Math.abs(calls[1].pose.qw-Math.SQRT1_2)<1e-10);
}
{
 const m = new EntityManager(), calls = [];
 m.applyUpdate({actorState:Object.assign(new ActorState(),{entityId:7,revision:1,posX:9})});
 m.onMovementFrame((e,f)=>calls.push([e.posX,f.sampleTick,f.batchTick,f.changedMask,f.baseline]));
 for(const movementTick of [0,15])
   for(const body of [[8,7,21,0,0,0,0,192,62,2],[8,7,32,0,192,62,2]])
     m.applyTimedUpdate({actorDelta:ActorDelta.decode(Uint8Array.from(body)),movementTick,movementMask:0n},16);
 assert.deepEqual(calls,[[0,0,16,1n,true],[0,15,16,1n,false]]);
}
{
 const manager = new EntityManager(), ticks = [];
 manager.onMovementFrame((e,f)=>ticks.push(f.sampleTick));
 const send=(rev,low)=>manager.applyTimedUpdate(EntityUpdate.decode(Uint8Array.from([
   10,5,8,7,192,62,rev,248,127,10,232,127,128+low,128,128,128,128,128,128,128,128,1
 ])),11);
 send(1,0);send(2,1);send(2,1);send(1,0);send(3,1);send(4,2);
 manager.applyUpdate({entityRemoved:{entityId:7,revision:4}});
 send(5,2);manager.clear();send(1,0);send(2,2);
 assert.deepEqual(ticks,[10,0,10,10,0,10,10,0]);
}
const timed = new EntityManager(), seen = [];
timed.onMovementFrame((entity,f)=>seen.push([entity.posX,f.sampleTick,f.batchTick,f.changedMask,f.baseline]));
timed.applyTimedCompactUpdate(Uint8Array.of(7,2,1,21,0,0,128,63),12,11);
timed.applyTimedUpdate({actorState:Object.assign(new ActorState(),{entityId:7,revision:1,posX:0}),movementTick:8},10);
timed.applyTimedCompactUpdate(Uint8Array.of(7,1,1),13,12);
assert.deepEqual(seen,[[0,8,10,0n,true],[1,11,12,1n,false]]);
timed.applyCompactUpdate(Uint8Array.of(7,3,1));
timed.applyCompactUpdate(Uint8Array.of(7,4,4));
timed.applyTimedCompactUpdate(Uint8Array.of(7,5,1),0,0);
timed.applyTimedUpdate({actorDelta:Object.assign(new ActorDelta(),{entityId:7,revision:6}),movementTick:15,movementMask:1n},16);
timed.applyTimedCompactUpdate(Uint8Array.of(7,7,129,128,128,128,128,128,128,128,128,1),18,17);
assert.deepEqual(seen.slice(2),[[1,0,0,1n,true],[1,0,0,1n,true],[1,15,16,1n,false],[1,17,18,(1n<<63n)|1n,false]]);
timed.onMovementFrame(()=>timed.clear());
timed.onMovementFrame(()=>assert.fail("second movement after clear"));
timed.onUpdate(()=>assert.fail("update after clear"));
timed.applyCompactUpdate(Uint8Array.of(7,8,1));
assert.equal(timed.get(7),undefined);
const clearing = new EntityManager();
clearing.applyTimedCompactUpdate(Uint8Array.of(7,9,1),10,9);
clearing.applyTimedCompactUpdate(Uint8Array.of(7,10,1),11,10);
clearing.onMovementFrame((e,f)=>{ if(f.sampleTick===9) clearing.clear(); assert.notEqual(f.sampleTick,10); });
clearing.onUpdate(()=>assert.fail("update during cleared replay"));
clearing.applyTimedUpdate({actorState:Object.assign(new ActorState(),{entityId:7,revision:8}),movementTick:8},10);
assert.equal(clearing.get(7),undefined);
const m = new EntityManager(); let order = [];
class Actor extends SyncedActor { onRemove() { assert.equal(m.get(this.entityId),undefined); order.push('hook'); } }
m.registerActor(Actor);
const off = m.onRemove(id => { assert.equal(m.get(id),undefined); order.push('listener'); });
const state = (id,revision) => m.applyUpdate({actorState:Object.assign(new ActorState(),{entityId:id,revision,items:[{id:1}]})});
const remove = (id,revision) => m.applyUpdate({entityRemoved:{entityId:id,revision}});
state(7,5); remove(7,4); assert.ok(m.get(7)); remove(7,5); assert.deepEqual(order,['hook','listener']);
remove(7,8); state(7,7); assert.equal(m.get(7),undefined); assert.equal(order.length,2); state(7,8);
let updates=0; m.onUpdate(()=>updates++);
m.applyUpdate({actorDelta:Object.assign(new ActorDelta(),{entityId:7,revision:9})}); assert.equal(m.get(7).items.length,1);
const compact=(id,revision,mask,body=new Uint8Array())=>{
 const header=new PbWriter().int64(id).uint64(revision).uint64(mask).finish();
 const bytes=new Uint8Array(header.length+body.length);bytes.set(header);bytes.set(body,header.length);m.applyCompactUpdate(bytes);
};
compact(7,10,1,ActorDelta.encode(Object.assign(new ActorDelta(),{entityId:99,revision:99,items:[]})));
assert.equal(updates,2);assert.equal(m.get(7).revision,10);assert.deepEqual(m.get(7).items,[]);
compact(7,9,1);compact(7,11,0);compact(99,11,1);
assert.throws(()=>compact(7,11,1,new Uint8Array([0x12,0xff])));assert.equal(updates,2);
compact(7,10,1);assert.equal(updates,3);
state(8,10);off();m.onRemove(()=>{order.push('listener');m.clear();});order=[];m.clear();assert.equal(order.length,4);assert.equal(m.getAll().size,0);
state(7,0);assert.ok(m.get(7));m.clear();
class ThrowingActor extends SyncedActor { onRemove(){throw new Error('hook');} }
m.registerActor(ThrowingActor);state(7,20);let called=false;m.onRemove(()=>called=true);
assert.throws(()=>m.clear(),/hook/);assert.equal(called,false);assert.equal(m.get(7),undefined);state(7,19);assert.equal(m.get(7),undefined);
// A compact datagram record can overtake the stream spawn of its entity.
const h=new EntityManager();let held=0;h.onUpdate(()=>held++);
const hstate=(id,revision)=>h.applyUpdate({actorState:Object.assign(new ActorState(),{entityId:id,revision,items:[{id:1}]})});
const hcompact=(id,revision,items)=>{
 const body=ActorDelta.encode(Object.assign(new ActorDelta(),{items}));const header=new PbWriter().int64(id).uint64(revision).uint64(1).finish();
 const bytes=new Uint8Array(header.length+body.length);bytes.set(header);bytes.set(body,header.length);h.applyCompactUpdate(bytes);
};
hcompact(5,4,[]);hcompact(5,6,[{id:1},{id:2}]);assert.equal(h.get(5),undefined);
hstate(5,5);assert.equal(h.get(5).revision,6);assert.equal(h.get(5).items.length,2);assert.equal(held,1);
hcompact(6,4,[{id:1},{id:2}]);h.applyUpdate({entityRemoved:{entityId:6,revision:4}});hstate(6,4);assert.equal(h.get(6).items.length,1);
for(let i=0;i<300;i++)hcompact(1000+i,1,[]);assert.equal(h._heldCount,256);assert.equal(h._heldCompact.size,256);
h.clear();assert.equal(h._heldCount,0);
// A re-held entity is the newest in the eviction order; each eviction asks for a resync.
const e=new EntityManager();const resyncs=[];const offResync=e.onResyncNeeded(id=>resyncs.push(id));
const estate=(id,revision)=>e.applyUpdate({actorState:Object.assign(new ActorState(),{entityId:id,revision,items:[{id:1}]})});
const ecompact=(id,revision,items)=>{
 const body=ActorDelta.encode(Object.assign(new ActorDelta(),{items}));const header=new PbWriter().int64(id).uint64(revision).uint64(1).finish();
 const bytes=new Uint8Array(header.length+body.length);bytes.set(header);bytes.set(body,header.length);e.applyCompactUpdate(bytes);
};
ecompact(1000,1,[]);ecompact(5,1,[]);estate(5,2);for(let i=1;i<100;i++)ecompact(1000+i,1,[]);
e.applyUpdate({entityRemoved:{entityId:5,revision:3}});ecompact(5,4,[{id:1},{id:2},{id:3}]);
for(let i=100;i<255;i++)ecompact(1000+i,1,[]);assert.equal(e._heldCount,256);assert.deepEqual(resyncs,[]);
for(let i=0;i<10;i++)ecompact(2000+i,1,[]);
assert.equal(e._heldCount,256);assert.deepEqual(resyncs,Array.from({length:10},(_,i)=>1000+i));assert.equal(e._heldCompact.get(5).length,1);
estate(5,3);assert.equal(e.get(5).revision,4);assert.equal(e.get(5).items.length,3);
offResync();e.clear();for(let i=0;i<257;i++)ecompact(3000+i,1,[]);assert.equal(resyncs.length,10);
// A callback that clears the manager stops the held-record replay.
for(const inSpawn of [false,true]){
 const c=new EntityManager();let cupdates=0;
 const cstate=(id,revision)=>c.applyUpdate({actorState:Object.assign(new ActorState(),{entityId:id,revision,items:[]})});
 const ccompact=(id,revision)=>{
  const body=ActorDelta.encode(Object.assign(new ActorDelta(),{items:[]}));const header=new PbWriter().int64(id).uint64(revision).uint64(1).finish();
  const bytes=new Uint8Array(header.length+body.length);bytes.set(header);bytes.set(body,header.length);c.applyCompactUpdate(bytes);
 };
 ccompact(7,2);ccompact(7,3);ccompact(7,4);
 if(inSpawn)c.onSpawn(()=>c.clear());
 c.onUpdate(()=>{cupdates++;c.clear();});
 cstate(7,1);
 assert.equal(cupdates,inSpawn?0:1);assert.equal(c.get(7),undefined);assert.equal(c._heldCount,0);assert.equal(c._heldCompact.size,0);
}
// A recovery full state rejected as stale requests the resync again (at most
// three times); a full state at least as new as the evicted records, a removal
// and clear() forget the request.
{
 let r,rs,filler;
 const reset=()=>{r=new EntityManager();rs=[];filler=100000;r.onResyncNeeded(id=>rs.push(id));};
 const rstate=(id,revision)=>r.applyUpdate({actorState:Object.assign(new ActorState(),{entityId:id,revision,items:[]})});
 const rcompact=(id,revision)=>{
  const body=ActorDelta.encode(Object.assign(new ActorDelta(),{items:[]}));const header=new PbWriter().int64(id).uint64(revision).uint64(1).finish();
  const bytes=new Uint8Array(header.length+body.length);bytes.set(header);bytes.set(body,header.length);r.applyCompactUpdate(bytes);
 };
 const evict=(id,...revs)=>{for(const rev of revs)rcompact(id,rev);while(rs.length===0)rcompact(++filler,1);assert.deepEqual(rs,[id]);};
 reset();evict(1,5,6);rstate(1,4);rcompact(1,8);for(let i=0;i<5;i++)rstate(1,7);
 assert.deepEqual(rs,[1,1,1,1]);assert.equal(r._pendingResync.size,0);
 reset();evict(2,5);rstate(2,5);rstate(2,4);assert.equal(rs.length,1);
 reset();evict(3,5);r.applyUpdate({entityRemoved:{entityId:3,revision:6}});rstate(3,5);assert.equal(rs.length,1);
 reset();evict(4,5);r.clear();assert.equal(r._pendingResync.size,0);
}
`

const csManagerContract = `using System;using System.Collections.Generic;using System.Linq;using Generated;using GolemEngine.Unity;
static class ManagerContract {
 class Actor : SyncedActor, IEntityLifecycle { public Action Remove; public Actor(long id,Action remove):base(id){Remove=remove;} public void OnSpawn(){} public void OnRemove(){Remove();} }
 static void Check(bool value,string message){if(!value)throw new Exception(message);}
 public static void Run(){
 {
  var manager=new EntityManager();var ticks=new List<ulong>();
  manager.OnMovementFrame((e,f)=>ticks.Add(f.SampleTick));
  void Send(byte rev,byte low) {
   manager.ApplyTimedUpdate(EntityUpdate.Decode(new byte[]{
    10,5,8,7,192,62,rev,248,127,10,232,127,(byte)(128+low),128,128,128,128,128,128,128,128,1
   }),11);
  }
  Send(1,0);Send(2,1);Send(2,1);Send(1,0);Send(3,1);Send(4,2);
  manager.ApplyUpdate(new EntityUpdate{EntityRemoved=new EntityRemoved{EntityId=7,Revision=4}});
  Send(5,2);manager.Clear();Send(1,0);Send(2,2);
  Check(ticks.SequenceEqual(new ulong[]{10,0,10,10,0,10,10,0}),"reset identity");
 }
 var legacy=new EntityManager();
 legacy.ApplyUpdate(new EntityUpdate{ActorState=new ActorState{EntityId=7,Revision=1,PosX=9}});
 var calls=new List<(float,ulong,ulong,ulong,bool)>();
 legacy.OnMovementFrame((e,f)=>calls.Add((((SyncedActor)e).PosX,f.SampleTick,f.BatchTick,f.ChangedMask,f.Baseline)));
 foreach(ulong tick in new ulong[]{0,15})
  foreach(var body in new[]{new byte[]{8,7,21,0,0,0,0,192,62,2},new byte[]{8,7,32,0,192,62,2}})
   legacy.ApplyTimedUpdate(new EntityUpdate{ActorDelta=ActorDelta.Decode(body),MovementTick=tick},16);
 Check(calls.Count==2 && calls[0]==(0f,0UL,16UL,1UL,true) && calls[1]==(0f,15UL,16UL,1UL,false),"legacy field presence");
 var timed=new EntityManager();
 var seen=new List<(float,ulong,ulong,ulong,bool)>();
 timed.OnMovementFrame((e,f)=>seen.Add((((SyncedActor)e).PosX,f.SampleTick,f.BatchTick,f.ChangedMask,f.Baseline)));
 timed.ApplyTimedCompactUpdate(new byte[]{99,7,2,1,21,0,0,128,63,255},1,8,12,11);
 timed.ApplyTimedUpdate(new EntityUpdate{ActorState=new ActorState{EntityId=7,Revision=1},MovementTick=8},10);
 // A malformed float must stop at the record end even if the next record has enough bytes.
 bool truncated=false;
 try { timed.ApplyTimedCompactUpdate(new byte[]{7,3,1,21,0,0,128,63},0,5,13,12); }
 catch (InvalidOperationException) { truncated=true; }
 Check(truncated,"cross-record read");
 timed.ApplyTimedCompactUpdate(new byte[]{7,1,1},0,3,13,12);
 Check(seen.Count==2 && seen[0]==(0f,8UL,10UL,0UL,true) && seen[1]==(1f,11UL,12UL,1UL,false),"timed replay");
 timed.ApplyCompactUpdate(new byte[]{7,3,1});
 timed.ApplyCompactUpdate(new byte[]{7,4,4});
 timed.ApplyTimedCompactUpdate(new byte[]{7,5,1},0,3,0,0);
 timed.ApplyTimedUpdate(new EntityUpdate{ActorDelta=new ActorDelta{EntityId=7,Revision=6},MovementTick=15,MovementMask=1},16);
 Check(seen.Count==5 && seen[2]==(1f,0UL,0UL,1UL,true) && seen[3]==seen[2] && seen[4]==(1f,15UL,16UL,1UL,false),"fallback");
 timed.OnMovementFrame((e,f)=>timed.Clear());
 timed.OnUpdate(_=>throw new Exception("update after clear"));
 timed.ApplyCompactUpdate(new byte[]{7,7,1});
 Check(timed.Get(7)==null,"clear skipped");
 timed.ApplyTimedCompactUpdate(new byte[]{7,9,1},0,3,10,9);
 timed.ApplyTimedCompactUpdate(new byte[]{7,10,1},0,3,11,10);
 timed.OnMovementFrame((e,f)=>{if(f.SampleTick==9) timed.Clear();Check(f.SampleTick!=10,"replayed after clear");});
 timed.ApplyTimedUpdate(new EntityUpdate{ActorState=new ActorState{EntityId=7,Revision=8},MovementTick=8},10);
 Check(timed.Get(7)==null,"replay did not clear");
 var m=new EntityManager();var order=new List<string>();
 m.RegisterActor(id=>new Actor(id,()=>{Check(m.Get(id)==null,"membership during hook");order.Add("hook");}));
 m.OnRemove(id=>{Check(m.Get(id)==null,"membership during notification");order.Add("listener");});
 Action<long,ulong> state=(id,rev)=>m.ApplyUpdate(new EntityUpdate{ActorState=new ActorState{EntityId=id,Revision=rev,Items=new List<Item>{new Item{Id=1}}}});
 Action<long,ulong> remove=(id,rev)=>m.ApplyUpdate(new EntityUpdate{EntityRemoved=new EntityRemoved{EntityId=id,Revision=rev}});
 state(7,5);remove(7,4);Check(m.Get(7)!=null,"stale removal");remove(7,5);Check(order.SequenceEqual(new[]{"hook","listener"}),"remove order");
 remove(7,8);state(7,7);Check(m.Get(7)==null&&order.Count==2,"tombstone");state(7,8);
 int updates=0;m.OnUpdate(_=>updates++);m.ApplyUpdate(new EntityUpdate{ActorDelta=new ActorDelta{EntityId=7,Revision=9}});Check(((Actor)m.Get(7)).Items.Count==1,"absent collection");
 Action<long,ulong,ulong,byte[]> compact=(id,rev,mask,body)=>m.ApplyCompactUpdate(new PbWriter().Int64(id).Uint64(rev).Uint64(mask).Finish().Concat(body).ToArray());
 compact(7,10,1,ActorDelta.Encode(new ActorDelta{EntityId=99,Revision=99,Items=new List<Item>()}));
 Check(updates==2&&((Actor)m.Get(7)).Revision==10&&((Actor)m.Get(7)).Items.Count==0,"compact parity/header/presence");
 compact(7,9,1,Array.Empty<byte>());compact(7,11,0,Array.Empty<byte>());compact(99,11,1,Array.Empty<byte>());
 bool failed=false;try{compact(7,11,1,new byte[]{0x12,0xff});}catch{failed=true;}Check(failed&&updates==2,"invalid compact");
 compact(7,10,1,Array.Empty<byte>());Check(updates==3,"equal revision");
 state(8,10);m.OnRemove(_=>{order.Add("listener");m.Clear();});order.Clear();m.Clear();Check(order.Count==4&&m.GetAll().Count==0,"reentrant clear");
 state(7,0);Check(m.Get(7)!=null,"clear revisions");m.Clear();
 m.RegisterActor(id=>new Actor(id,()=>{throw new Exception("hook");}));state(7,20);bool called=false;m.OnRemove(_=>called=true);
 failed=false;try{m.Clear();}catch{failed=true;}Check(failed&&!called&&m.Get(7)==null,"throw ordering");state(7,19);Check(m.Get(7)==null,"throw reset revisions");
 // A compact datagram record can overtake the stream spawn of its entity.
 var h=new EntityManager();int held=0;h.OnUpdate(_=>held++);
 Action<long,ulong> hstate=(id,rev)=>h.ApplyUpdate(new EntityUpdate{ActorState=new ActorState{EntityId=id,Revision=rev,Items=new List<Item>{new Item{Id=1}}}});
 Action<long,ulong,List<Item>> hcompact=(id,rev,items)=>h.ApplyCompactUpdate(new PbWriter().Int64(id).Uint64(rev).Uint64(1).Finish().Concat(ActorDelta.Encode(new ActorDelta{Items=items})).ToArray());
 hcompact(5,4,new List<Item>());hcompact(5,6,new List<Item>{new Item{Id=1},new Item{Id=2}});Check(h.Get(5)==null,"held record created an entity");
 hstate(5,5);var a=(SyncedActor)h.Get(5);Check(a.Revision==6&&a.Items.Count==2&&held==1,"held records not replayed");
 hcompact(6,4,new List<Item>{new Item{Id=1},new Item{Id=2}});h.ApplyUpdate(new EntityUpdate{EntityRemoved=new EntityRemoved{EntityId=6,Revision=4}});
 hstate(6,4);Check(((SyncedActor)h.Get(6)).Items.Count==1,"removal kept held records");
 for(int i=0;i<300;i++)hcompact(1000+i,1,new List<Item>());
 for(long id=1000;id<1300;id++){hstate(id,1);}
 Check(held==1+256,"held records unbounded");h.Clear();
 // A re-held entity is the newest in the eviction order; each eviction asks for a resync.
 var e=new EntityManager();IEntityResyncNotifier notifier=e;var resyncs=new List<long>();notifier.OnResyncNeeded(id=>resyncs.Add(id));int eheld=0;e.OnUpdate(_=>eheld++);
 Action<long,ulong> estate=(id,rev)=>e.ApplyUpdate(new EntityUpdate{ActorState=new ActorState{EntityId=id,Revision=rev,Items=new List<Item>{new Item{Id=1}}}});
 Action<long,ulong,List<Item>> ecompact=(id,rev,items)=>e.ApplyCompactUpdate(new PbWriter().Int64(id).Uint64(rev).Uint64(1).Finish().Concat(ActorDelta.Encode(new ActorDelta{Items=items})).ToArray());
 ecompact(1000,1,new List<Item>());ecompact(5,1,new List<Item>());estate(5,2);for(int i=1;i<100;i++)ecompact(1000+i,1,new List<Item>());
 e.ApplyUpdate(new EntityUpdate{EntityRemoved=new EntityRemoved{EntityId=5,Revision=3}});
 ecompact(5,4,new List<Item>{new Item{Id=1},new Item{Id=2},new Item{Id=3}});
 for(int i=100;i<255;i++)ecompact(1000+i,1,new List<Item>());Check(resyncs.Count==0,"evicted before the cap");
 for(int i=0;i<10;i++)ecompact(2000+i,1,new List<Item>());
 Check(resyncs.SequenceEqual(Enumerable.Range(1000,10).Select(i=>(long)i)),"eviction order");
 eheld=0;estate(5,3);var re=(SyncedActor)e.Get(5);Check(re.Revision==4&&re.Items.Count==3&&eheld==1,"evicted the newest held entity");
 // A callback that clears the manager stops the held-record replay.
 foreach(var inSpawn in new[]{false,true}){
  var c=new EntityManager();int cupdates=0;
  Action<long,ulong> cstate=(id,rev)=>c.ApplyUpdate(new EntityUpdate{ActorState=new ActorState{EntityId=id,Revision=rev}});
  Action<long,ulong> ccompact=(id,rev)=>c.ApplyCompactUpdate(new PbWriter().Int64(id).Uint64(rev).Uint64(1).Finish().Concat(ActorDelta.Encode(new ActorDelta{Items=new List<Item>()})).ToArray());
  ccompact(7,2);ccompact(7,3);ccompact(7,4);
  if(inSpawn)c.OnSpawn(_=>c.Clear());
  c.OnUpdate(_=>{cupdates++;c.Clear();});
  cstate(7,1);
  Check(cupdates==(inSpawn?0:1)&&c.Get(7)==null,"replay continued after Clear");
  var heldCount=(int)typeof(EntityManager).GetField("_heldCount",System.Reflection.BindingFlags.NonPublic|System.Reflection.BindingFlags.Instance).GetValue(c);Check(heldCount==0,"Clear left replayed records held");
 }
 // A recovery full state rejected as stale requests the resync again (at most three times); a full state at least
 // as new as the evicted records, a removal and Clear forget the request.
 {
  EntityManager r=null;var rs=new List<long>();long filler=100000;
  Action reset=()=>{r=new EntityManager();rs.Clear();filler=100000;((IEntityResyncNotifier)r).OnResyncNeeded(id=>rs.Add(id));};
  Action<long,ulong> rstate=(id,rev)=>r.ApplyUpdate(new EntityUpdate{ActorState=new ActorState{EntityId=id,Revision=rev}});
  Action<long,ulong> rcompact=(id,rev)=>r.ApplyCompactUpdate(new PbWriter().Int64(id).Uint64(rev).Uint64(1).Finish().Concat(ActorDelta.Encode(new ActorDelta{Items=new List<Item>()})).ToArray());
  Action<long,ulong[]> evict=(id,revs)=>{foreach(var rev in revs)rcompact(id,rev);while(rs.Count==0)rcompact(++filler,1);Check(rs.SequenceEqual(new[]{id}),"eviction");};
  Func<int> pending=()=>((System.Collections.ICollection)typeof(EntityManager).GetField("_pendingResync",System.Reflection.BindingFlags.NonPublic|System.Reflection.BindingFlags.Instance).GetValue(r)).Count;
  reset();evict(1,new ulong[]{5,6});rstate(1,4);rcompact(1,8);for(int i=0;i<5;i++)rstate(1,7);
  Check(rs.SequenceEqual(new long[]{1,1,1,1})&&pending()==0,"stale retries");
  reset();evict(2,new ulong[]{5});rstate(2,5);rstate(2,4);Check(rs.Count==1,"an applied full state kept the resync");
  reset();evict(3,new ulong[]{5});r.ApplyUpdate(new EntityUpdate{EntityRemoved=new EntityRemoved{EntityId=3,Revision=6}});rstate(3,5);Check(rs.Count==1,"a removal kept the resync");
  reset();evict(4,new ulong[]{5});r.Clear();Check(pending()==0,"Clear kept the resync");
 }
 }
}
`

const jsEventManagerContract = `import assert from 'node:assert/strict';
import { EntityManager } from './out/EntityManager.js';
import { EventManager } from './out/EventManager.js';
import { SyncedActor } from './out/ActorSynced.js';
import { SyncedBeacon } from './out/BeaconSynced.js';
import { PbWriter } from 'golem-engine';
const entities = new EntityManager(); const events = new EventManager(entities); const order=[];
const actor=new SyncedActor(1);actor.onHit=()=>order.push('hook');const beacon=new SyncedBeacon(2);
entities._entities.set(1,actor);entities._entities.set(2,beacon);
const registrations=[];
for(const name of ['Hit','Pulse']) { const original=events['on'+name].bind(events);events['on'+name]=fn=>{registrations.push(name);return original(fn);}; }
events.onHit(()=>order.push('typed'));registrations.length=0;
const calls=[];const stop=events.subscribeEntityEvents((entity,name,event)=>{order.push('composite');calls.push([entity,name,event]);});
assert.deepEqual(registrations,['Hit','Pulse']);
const other=[];const stopOther=events.subscribeEntityEvents((entity,name)=>other.push(name));
const hit={entityId:1};events.applyUpdate({hit});assert.deepEqual(order,['hook','typed','composite']);assert.deepEqual(calls,[[actor,'Hit',hit]]);
events.applyUpdate({pulse:{entityId:2}});assert.equal(calls[1][0],beacon);assert.equal(calls[1][1],'Pulse');
events.applyUpdate({hit:{entityId:2}});events.applyUpdate({hit:{entityId:99}});events.applyUpdate({notice:{}});events.applyUpdate({private:{}});assert.equal(calls.length,2);
stop();stop();events.applyUpdate({hit});assert.equal(calls.length,2);assert.deepEqual(other,['Hit','Pulse','Hit']);
stopOther();events.applyRaw(new PbWriter().tag(1,2).bytes(new Uint8Array([8,1])).finish());assert.equal(other.length,3);
// Global/session-only managers return a valid empty composite (covered by the
// generated framework consumers); independent listeners survive this cleanup.
assert.deepEqual(order.slice(-2),['hook','typed']);
`

// World manager contracts: ClearWorld drops one world type by its WorldName,
// notifies cleared listeners only when a value was held, ignores unknown
// names and satisfies the runtimes' optional clearer contracts.
const goWorldManagerContract = `package generated
import("reflect";"testing";golemclient "github.com/demiurgos-hub/golem-engine/golem-go-client")
var _ golemclient.WorldManagerLike = (*WorldManager)(nil)
var _ golemclient.WorldClearer = (*WorldManager)(nil)
func TestWorldManagerClear(t *testing.T) {
 m:=NewWorldManager();var log []string
 m.OnArenaUpdate(func(*ArenaData){log=append(log,"update")});m.OnArenaCleared(func(){log=append(log,"cleared")})
 m.ClearWorld((&ArenaData{}).WorldName());if len(log)!=0 {t.Fatal("clear without a value notified")}
 m.ApplyUpdate(&WorldUpdate{Payload:&WorldUpdate_ArenaData{ArenaData:&ArenaData{Counts:[]int32{1}}}})
 m.ApplyUpdate(&WorldUpdate{Payload:&WorldUpdate_CatalogData{CatalogData:&CatalogData{}}})
 m.ClearWorld("Unknown");m.ClearWorld("arena");if m.Arena()==nil {t.Fatal("unknown name cleared")}
 m.ClearWorld("Arena");if m.Arena()!=nil||m.Catalog()==nil {t.Fatal("ClearWorld cleared the wrong world")}
 if !reflect.DeepEqual(log,[]string{"update","cleared"}) {t.Fatal(log)}
}
`

const jsWorldManagerCheck = `import type { WorldManagerLike } from 'golem-engine';
import { WorldManager } from './WorldManager.js';
const manager: WorldManagerLike = new WorldManager();
export const clearThroughContract = (name: string): void => manager.clearWorld?.(name);
`

const jsWorldManagerContract = `import assert from 'node:assert/strict';
import { WorldManager } from './out/WorldManager.js';
import { clearThroughContract } from './out/world_check.js';
const m=new WorldManager();const log=[];
m.onArenaUpdate(()=>log.push('update'));const off=m.onArenaCleared(()=>log.push('cleared'));m.onArenaCleared(()=>log.push('second'));
m.clearWorld('Arena');assert.deepEqual(log,[]);
m.applyUpdate({arenaData:{counts:[1],items:{}}});m.applyUpdate({catalogData:{items:{}}});
m.clearWorld('Unknown');m.clearWorld('arena');assert.ok(m.arena);
m.clearWorld('Arena');assert.equal(m.arena,undefined);assert.ok(m.catalog);assert.deepEqual(log,['update','cleared','second']);
off();m.applyUpdate({arenaData:{counts:[],items:{}}});m.clearWorld('Arena');assert.deepEqual(log,['update','cleared','second','update','second']);
clearThroughContract('Catalog');
`

const csWorldManagerContract = `using System;using System.Collections.Generic;using System.Linq;using Generated;using GolemEngine.Unity;
static class WorldContract {
 static void Check(bool value,string message){if(!value)throw new Exception(message);}
 public static void Run(){
 var m=new WorldManager();IWorldClearer clearer=m;IWorldManager manager=m;var log=new List<string>();
 m.OnArenaUpdate(_=>log.Add("update"));m.OnArenaCleared(()=>log.Add("cleared"));
 clearer.ClearWorld("Arena");Check(log.Count==0,"clear without a value notified");
 manager.ApplyUpdate(new WorldUpdate{ArenaData=new ArenaData()});m.ApplyUpdate(new WorldUpdate{CatalogData=new CatalogData()});
 clearer.ClearWorld("Unknown");clearer.ClearWorld("arena");Check(m.Arena!=null,"unknown name cleared");
 clearer.ClearWorld("Arena");Check(m.Arena==null&&m.Catalog!=null,"ClearWorld cleared the wrong world");
 Check(log.SequenceEqual(new[]{"update","cleared"}),"cleared notification");
 }
}
`
