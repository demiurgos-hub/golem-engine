package golem

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
	"github.com/demiurgos-hub/golem-engine/golem/snapshot"
)

func TestMigrationQueue(t *testing.T) {
	var q migrationQueue
	for range maxTransfers {
		if !q.reserve() {
			t.Fatal("early refusal")
		}
	}
	if q.reserve() {
		t.Fatal("unbounded admission")
	}
	for i := range 6 {
		q.publish(&migration{id: uint64(i + 1), lane: migrationLane{WorkerID(i / 2), loginMove}})
	}
	for _, id := range []uint64{1, 3, 5, 2, 4, 6} {
		m := q.claim()
		if m.id != id || q.recall(m, ErrAuthority) {
			t.Fatal(id)
		}
		m.resolve(nil)
		if m.status() != landed {
			t.Fatal(m.status())
		}
	}
	if q.claim() != nil {
		t.Fatal("duplicate claim")
	}
}
func TestMigrationRecallRace(t *testing.T) {
	for range 100 {
		var q migrationQueue
		m := &migration{started: time.Now()}
		q.publish(m)
		done := make(chan *migration, 1)
		go func() { done <- q.claim() }()
		if q.recall(m, ErrAuthority) == (<-done != nil) || q.claim() != nil {
			t.Fatal("ownership split")
		}
	}
}

func TestSessionBurstBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		a, b := ws[0], ws[1]
		n := 0
		for i := range 100 {
			sid := int64(i + 1)
			bindTestRoute(a, sid)
			if err := a.MoveSession(sid, b.id, func(w *Worker, s *Session, err error) {
				n++
				if w != b || err != nil || s.ID != int64(n) {
					t.Fatal(n, s.ID, err)
				}
				time.Sleep(1200 * time.Microsecond)
			}); err != nil {
				t.Fatal(err)
			}
		}
		a.publishSessions()
		if len(a.sessionIDs()) != 100 || len(b.sessionIDs()) != 0 {
			t.Fatal("missing transit broadcasts")
		}
		started := time.Now()
		for range 20 {
			start := time.Now()
			prev := n
			if err := b.step(.02, 20*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			if n-prev != 5 {
				t.Fatal("unexpected admissions", n-prev)
			}
			time.Sleep(20*time.Millisecond - time.Since(start))
		}
		a.settleSessions(false)
		if time.Since(started) > time.Second || len(a.sessionIDs()) != 0 || len(b.sessionIDs()) != 100 || a.gateway.moving.Load() != 0 {
			t.Fatal("failed to drain")
		}
	})
}

func TestMigrationStalledClaim(t *testing.T) {
	for _, phase := range []string{"admission", "arrival", "completion"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ws := scheduledWorkers(t, 3)
				src, dst := ws[0], ws[1]
				stalled := func() {
					before := src.progress.tick.Load()
					time.Sleep(250 * time.Millisecond)
					if src.progress.tick.Load() < before+11 || dst.gateway.root.WorkerHealth(time.Second)[dst.id].ActiveMigration == 0 {
						t.Error("source stopped or missing claim")
					}
				}
				if phase == "admission" {
					dst.AdmitTransfer(func(int64, Point) error { stalled(); return nil })
				}
				if phase == "arrival" {
					dst.OnArrival(func(Entity, WorkerID) { stalled() })
				}
				calls := 0
				src.OnTick(func(float64, *Worker) {
					if src.Tick() == 2 {
						sendTestTeleport(t, src, dst, 1, func() {
							if phase == "completion" {
								stalled()
							}
							calls++
						})
					}
				})
				runScheduledWorkers(t, ws, time.Second)
				if calls != 1 || src.Stats().Transfers != 1 || dst.Stats().Pending != 0 || ws[2].Tick() < 48 {
					t.Fatal(calls, src.Stats(), dst.Stats())
				}
			})
		})
	}
}

func TestMigrationInFlightCapture(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		root := src.gateway.root
		e := &meshEntity{walkingEntity: person(1, 0)}
		if err := src.CreateEntity(e, 71); err != nil {
			t.Fatal(err)
		}
		before := src.gateway.authority(1)
		var sequence []int
		send := func(n int) {
			if err := SendRequest(dst, 1, n, func(w *Worker, got Entity, v int) {
				if got != e || (w == src) != refuse {
					t.Fatal("command target")
				}
				sequence = append(sequence, v)
			}); err != nil {
				t.Fatal(err)
			}
		}
		send(1)
		done := src.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
		src.publishDepartures()
		if root.AuthoritativeCount() != 1 || src.Len()+dst.Len() != 0 || src.AuthorityGeneration(1) != 0 || src.gateway.authority(1).lifetime != before.lifetime {
			t.Fatal("invalid transit authority")
		}
		if _, ok := src.OwnedEntity(1, 71); ok || src.SetOwner(1, 2) || dst.CreateEntity(person(1, 100)) == nil {
			t.Fatal("exposed suspended ownership")
		}
		send(2)
		save := queueMeshCapture(root)
		src.capturePendingSnapshot()
		dst.capturePendingSnapshot()
		if c := root.gateway.snapshots.active.Load(); c == nil || c.parts[0].captured || c.parts[1].captured {
			t.Fatal("saved in flight")
		}
		errBlocked := errors.New("admission rejected")
		if refuse {
			dst.AdmitTransfer(func(int64, Point) error { return errBlocked })
		}
		dst.drainArrivals(time.Second)
		dst.capturePendingSnapshot()
		if root.gateway.snapshots.active.Load().parts[1].captured {
			t.Fatal("captured before settlement")
		}
		src.settleEntities(false)
		if err := <-done; errors.Is(err, errBlocked) != refuse {
			t.Fatal(err)
		}
		send(3)
		src.drainRequests()
		dst.drainRequests()
		if !slices.Equal(sequence, []int{1, 2, 3}) || src.TakeCommandQueueStats().Reserved+dst.TakeCommandQueueStats().Reserved != 0 {
			t.Fatal(sequence)
		}
		src.capturePendingSnapshot()
		dst.capturePendingSnapshot()
		result := <-save
		records, err := snapshot.Decode(result.data, "fp")
		if err != nil || result.err != nil || len(records) != 1 || records[0].EntityID != 1 {
			t.Fatal(records, err, result.err)
		}
		if (string(records[0].StateData) == "0 777") != refuse {
			t.Fatal("wrong capture pose", records)
		}
	}
}

func TestMigrationRecallAndClaimedDeletion(t *testing.T) {
	for _, claim := range []bool{false, true} {
		ws := scheduledWorkers(t, 2)
		src, dst := ws[0], ws[1]
		for id := int64(1); id <= 2; id++ {
			if err := src.CreateEntity(person(id, float64(id))); err != nil {
				t.Fatal(err)
			}
		}
		if err := src.SetAuthorityGroup(1, 2); err != nil {
			t.Fatal(err)
		}
		count := 0
		if err := src.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
			count++
			if e != nil || !errors.Is(err, ErrAuthority) || (w == dst) != claim {
				t.Fatal("completion charged to wrong owner", err)
			}
		}); err != nil {
			t.Fatal(err)
		}
		src.publishDepartures()
		if claim {
			dst.AdmitTransfer(func(id int64, _ Point) error {
				if id == 1 {
					src.DeleteEntity(1)
				}
				return nil
			})
		} else {
			src.DeleteEntity(1)
		}
		dst.drainArrivals(time.Second)
		src.settleEntities(false)
		src.drainTeleports()
		if count != 1 || src.gateway.authority(1).lifetime != 0 || src.gateway.root.AuthoritativeCount() != 1 || dst.Stats().Pending != 0 {
			t.Fatal("lost cancellation", count)
		}
	}
}

func TestMigrationUnclaimedShutdown(t *testing.T) {
	ws := testWorkers(t)
	src, dst := ws[0], ws[2]
	e := person(1, -100)
	if err := src.CreateEntity(e); err != nil {
		t.Fatal(err)
	}
	done := src.Teleport(1, TeleportTarget{Position: p.Vec3{X: 100}})
	src.publishDepartures()
	src.gateway.shutdown()
	if err := <-done; !errors.Is(err, ErrServerNotRunning) {
		t.Fatal(err)
	}
	if got, _ := src.Get(1); got != e || e.x != -100 || dst.Stats().Pending != 0 || src.incident != 0 || dst.incident != 0 {
		t.Fatal("failed to restore unclaimed transfer")
	}
}

type replaceOnRemoval struct {
	*walkingEntity
	replace func()
}

func (e *replaceOnRemoval) OnRemove() { e.replace() }

func TestMigrationCompletionIgnoresReplacement(t *testing.T) {
	ws := scheduledWorkers(t, 2)
	a, b := ws[0], ws[1]
	replacement := person(1, 100)
	original := &replaceOnRemoval{person(1, 0), func() {
		if err := b.CreateEntity(replacement); err != nil {
			t.Fatal(err)
		}
	}}
	if err := a.CreateEntity(original); err != nil {
		t.Fatal(err)
	}
	b.OnArrival(func(e Entity, _ WorkerID) { b.DeleteEntity(e.EntityID()) })
	calls := 0
	if err := a.TeleportOnTick(1, TeleportTarget{Position: p.Vec3{X: 100}}, func(w *Worker, e Entity, err error) {
		calls++
		if w != b || e != nil || !errors.Is(err, ErrAuthority) {
			t.Fatal("stale completion", e, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	driveWorker(t, b)
	driveWorker(t, a)
	if e, _ := b.Get(1); calls != 1 || e != replacement {
		t.Fatal(calls, e)
	}
}

func TestMigrationSessionFollowsOfferedTarget(t *testing.T) {
	ws := scheduledWorkers(t, 3)
	a, b, c := ws[0], ws[1], ws[2]
	bindTestRoute(a, 7)
	if err := b.CreateEntity(person(1, 100)); err != nil {
		t.Fatal(err)
	}
	calls := 0
	if err := a.MoveSessionToEntity(7, 1, func(w *Worker, s *Session, err error) {
		if err != nil || w != c || s.ID != 7 {
			t.Fatal("wrong session landing", err)
		}
		calls++
	}); err != nil {
		t.Fatal(err)
	}
	a.publishSessions()
	done := b.Teleport(1, TeleportTarget{Position: p.Vec3{X: 200}})
	b.publishDepartures()
	a.settleSessions(false)
	if b.arrivals.claim() != nil || calls != 0 {
		t.Fatal("stale login still claimable")
	}
	driveWorker(t, c)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	driveWorker(t, a)
	driveWorker(t, c)
	driveWorker(t, a)
	if calls != 1 || a.gateway.moving.Load() != 0 || len(c.sessionIDs()) != 1 {
		t.Fatal(calls)
	}
}

type refusingImportWorld struct {
	*workerAssemblyWorld
	phase string
	err   error
}

func (w *refusingImportWorld) ImportAssembly(image p.Assembly) (p.AssemblyHandles, error) {
	if w.phase == "import" {
		return p.AssemblyHandles{}, w.err
	}
	return w.workerAssemblyWorld.ImportAssembly(image)
}
func (w *refusingImportWorld) DestroyBody(h p.BodyHandle, r p.CleanupReason) error {
	err := w.workerAssemblyWorld.DestroyBody(h, r)
	if w.phase == "rollback" {
		return errors.Join(err, w.err)
	}
	return err
}
func TestMigrationBackendFaults(t *testing.T) {
	for _, phase := range []string{"export", "import", "placement", "rollback"} {
		t.Run(phase, func(t *testing.T) {
			tx, source, target := workerAssemblyFixture(t)
			a, b := tx.src, tx.dst
			if err := a.SetAuthorityGroup(1, 2); err != nil {
				t.Fatal(err)
			}
			fault := errors.New("injected " + phase)
			b.physics.world = &refusingImportWorld{target, phase, fault}
			if phase == "export" {
				source.projectionError = fault
			}
			if phase == "placement" || phase == "rollback" {
				target.landing = func(p.BodyHandle, float32, []p.BodyHandle) bool { return false }
			}
			restored := 0
			a.OnTransferReturn(func(e Entity, _ WorkerID, err error) {
				if err == nil || a.AuthorityGeneration(e.EntityID()) == 0 {
					t.Fatal("partial return")
				}
				restored++
			})
			before := a.physics.agents[1]
			result := a.Teleport(1, TeleportTarget{})
			a.publishDepartures()
			b.drainArrivals(time.Second)
			a.settleEntities(false)
			err := <-result
			if err == nil || phase != "placement" && !errors.Is(err, fault) {
				t.Fatal(err)
			}
			if len(target.bodies) != 0 || len(source.bodies) != 2 || before != a.physics.agents[1] || a.Len() != 2 || b.Len() != 0 || a.incident != 0 || b.incident != 0 {
				t.Fatal("incomplete restoration")
			}
			if (phase == "rollback") != (b.fault != nil) {
				t.Fatal("wrong fault disposition", b.fault)
			}
			if phase == "export" && restored != 0 || phase != "export" && restored != 2 {
				t.Fatal("return notifications", restored)
			}
		})
	}
}

func TestMigrationWaitsForTraversal(t *testing.T) {
	for _, member := range []int64{1, 2} {
		ws := testWorkers(t)
		a, b := ws[0], ws[1]
		for _, w := range ws {
			if err := w.SetSurfaceNavigation(&navigationTestBackend{revision: 1}, NavigationConfig{}); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []int64{1, 2} {
			e := &navigationTestEntity{id: id}
			e.SetPosition3D(-40, 0, 0)
			if err := a.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
		}
		if err := a.SetAuthorityGroup(1, 2); err != nil {
			t.Fatal(err)
		}
		cfg := transferNavConfig
		cfg.StagedPhysics = false
		if err := a.AttachNavigation(member, cfg); err != nil {
			t.Fatal(err)
		}
		calls := 0
		if err := a.TeleportOnTick(1, TeleportTarget{}, func(w *Worker, e Entity, err error) {
			if w != a || e == nil || !errors.Is(err, ErrWorkerBusy) {
				t.Fatal(err)
			}
			calls++
		}); err != nil {
			t.Fatal(err)
		}
		action := &navigationTestTraversal{}
		agent := a.navigation.agents[member]
		agent.traversal = &navigationTraversal{action: action}
		agent.state.Mode = NavigationTraversing
		a.publishDepartures()
		a.settleEntities(false)
		a.drainTeleports()
		if err := <-a.Teleport(1, TeleportTarget{}); !errors.Is(err, ErrWorkerBusy) {
			t.Fatal(err)
		}
		if err := a.publish(); err != nil {
			t.Fatal(err)
		}
		if calls != 1 || action.cancelled != 0 || len(a.outgoing) != 0 || !a.footprint.published.Load().contains(1) || b.Stats().Pending != 0 {
			t.Fatal(calls, action.cancelled, b.Stats())
		}
		if err := a.StopNavigation(member); err != nil {
			t.Fatal(err)
		}
		if err := a.publish(); err != nil {
			t.Fatal(err)
		}
		acceptGroup(t, b)
		if action.cancelled != 1 || b.Len() != 2 || a.Len() != 0 {
			t.Fatal("traversal ownership", action.cancelled, a.Len(), b.Len())
		}
	}
}

func TestMigrationFailedParkReturnsBeforeDeletion(t *testing.T) {
	for _, deleted := range []int64{0, 1, 2} {
		tx, world, _ := workerAssemblyFixture(t)
		a, b := tx.src, tx.dst
		if err := a.SetAuthorityGroup(1, 2); err != nil {
			t.Fatal(err)
		}
		failure := errors.New("park refused")
		world.parkErr = failure
		events := ""
		a.OnTransferSuspend(func(e Entity, _ WorkerID) {
			events += "S"
			if e.EntityID() == 1 && deleted != 0 {
				a.DeleteEntity(deleted)
			}
		})
		var retry <-chan error
		a.OnTransferReturn(func(e Entity, _ WorkerID, err error) {
			events += "R"
			if err != failure || a.Len() < 2 || a.transferring || retry == nil && b.Stats().Pending != 0 {
				t.Fatal("partial return", err)
			}
			if e.EntityID() == 1 {
				if err := a.CreateEntity(person(3, -80)); err != nil {
					t.Fatal(err)
				}
				if deleted == 0 {
					retry = a.Teleport(1, TeleportTarget{})
				}
			}
		})
		if err := a.TeleportOnTick(1, TeleportTarget{}, func(w *Worker, e Entity, err error) {
			events += "C"
			if w != a || deleted == 1 && (e != nil || !errors.Is(err, ErrAuthority)) || deleted != 1 && (e == nil || err != failure) {
				t.Fatal("wrong completion", e, err)
			}
		}); err != nil {
			t.Fatal(err)
		}
		a.publishDepartures()
		if deleted != 0 {
			if err := a.CreateEntity(person(deleted, -70)); err != nil {
				t.Fatal(err)
			}
		}
		a.settleEntities(false)
		a.drainTeleports()
		a.drainTeleports()
		if events != "SSRRC" || a.teleportCount != 0 {
			t.Fatal(events, a.teleportCount)
		}
		if retry != nil {
			world.parkErr = nil
			a.OnTransferSuspend(nil)
			a.OnTransferReturn(nil)
			acceptGroup(t, b)
			if err := <-retry; err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestMigrationRefusalWindows(t *testing.T) {
	for _, hz := range []int{1, 20, 50, 59} {
		for _, moving := range []bool{false, true} {
			ws := scheduledWorkers(t, 3)
			a, b := ws[0], ws[1]
			a.config.TickRate = hz
			e := person(1, 100)
			if err := a.CreateEntity(e); err != nil {
				t.Fatal(err)
			}
			b.AdmitTransfer(func(int64, Point) error { return ErrWorkerBusy })
			a.offerCrossing(1, b.id)
			acceptGroup(t, b)
			wait := hz
			if moving {
				wait = (hz + 3) / 4
			}
			for i := 1; i <= wait; i++ {
				a.tick++
				if moving {
					e.x += .1
				}
				a.offerCrossing(1, b.id)
				if (a.outgoing[1] != nil) != (i == wait) {
					t.Fatal(hz, moving, i, wait)
				}
			}
			acceptGroup(t, b)
			b.AdmitTransfer(nil)
			a.offerCrossing(1, b.id)
			if a.outgoing[1] == nil {
				t.Fatal("policy change ignored")
			}
		}
	}
}

func TestMigrationStallRequiresProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ws := scheduledWorkers(t, 2)
		a, b := ws[0], ws[1]
		if err := a.CreateEntity(person(1, 100)); err != nil {
			t.Fatal(err)
		}
		a.offerCrossing(1, b.id)
		a.publishDepartures()
		time.Sleep(10 * time.Second)
		a.settleEntities(false)
		for range 80 {
			a.tick++
			a.offerCrossing(1, b.id)
		}
		if a.Len() != 1 || a.outgoing[1] != nil || a.Stats().Recalled != 1 {
			t.Fatal(a.Stats())
		}
		b.progress.record(1)
		a.offerCrossing(1, b.id)
		if a.outgoing[1] == nil {
			t.Fatal("no recovery")
		}
		time.Sleep(11 * time.Second)
		a.publishDepartures()
		a.settleEntities(false)
		a.offerCrossing(1, b.id)
		if a.Len() != 1 || a.outgoing[1] != nil || b.Stats().Pending != 0 {
			t.Fatal("suspended for stalled worker")
		}
	})
}

func TestMigrationLocalRefusalPolicyAndReuse(t *testing.T) {
	tx, src, _ := workerAssemblyFixture(t)
	a, b := tx.src, tx.dst
	b.AdmitTransfer(func(int64, Point) error { return nil })
	state := src.bodies[a.physics.agents[1].body]
	state.Pose.Position.X = 0
	state.Anchor.Position.X = 0
	src.bodies[state.Handle] = state
	tx.members[0].entity.(*navigationTestEntity).SetPosition3D(0, 0, 0)
	src.projectionError = errors.New("source export failed")
	a.offerCrossing(1, b.id)
	a.publishDepartures()
	if !errors.Is(a.departures[0].failure, src.projectionError) {
		t.Fatal(a.departures[0].failure)
	}
	a.settleEntities(false)
	a.offerCrossing(1, b.id)
	if a.outgoing[1] != nil || a.blocked[1].revision == 0 {
		t.Fatal("lost destination policy")
	}
	a.DeleteEntity(1)
	if _, ok := a.blocked[1]; ok {
		t.Fatal("refusal survived deletion")
	}
}

func TestMigrationRefusalClearsOnRegionChange(t *testing.T) {
	for _, home := range []bool{false, true} {
		ws := scheduledWorkers(t, 3)
		a, b, c := ws[0], ws[1], ws[2]
		e := person(1, 100)
		if err := a.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
		b.AdmitTransfer(func(int64, Point) error { return ErrWorkerBusy })
		a.offerCrossing(1, b.id)
		acceptGroup(t, b)
		if _, ok := a.blocked[1]; !ok {
			t.Fatal("missing refusal")
		}
		if home {
			e.SetPosition(0, 0)
			if err := a.publishEntity(e); err != nil {
				t.Fatal(err)
			}
			if _, ok := a.blocked[1]; ok {
				t.Fatal("retained refusal at home")
			}
			e.SetPosition(100, 0)
		} else {
			e.SetPosition(200, 0)
		}
		if err := a.publishEntity(e); err != nil {
			t.Fatal(err)
		}
		if a.outgoing[1] == nil || (!home && c.Stats().Pending != 1) {
			t.Fatal("unrelated refusal prevented admission")
		}
		a.settleEntities(true)
	}
}
