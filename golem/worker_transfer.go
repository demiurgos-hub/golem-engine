package golem

import (
	"errors"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// The backend owns portable records and local body, shape and joint identities.
var (
	transfer2D             = transferAdapter{component: component2D, pose: pose2D, prepare: prepareTransfer2D}
	transfer3D             = transferAdapter{component: physicsComponent, pose: physicsTransferPose, prepare: preparePhysicsAssembly}
	prepareContactTransfer = stageContactTransfer
)

type transferAdapter struct {
	// Return only attached entities. Traversal includes helper bodies, but
	// stops at static geometry instead of following unrelated world joints.
	component func(*Worker, int64) (physicalComponent, error)
	pose      func(*Worker, int64) (p.Pose, bool, error)
	prepare   func(*workerTransfer) (transferStage, error)
}

type physicalComponent struct {
	ids               []int64
	jointed, anchored bool
}

// workerTransfer and its live entities are borrowed only while both execution
// slots are held. A local teleport has src == dst. The exclusion set includes
// every member, including those represented by a proxy on the destination.
type workerTransfer struct {
	src, dst  *Worker
	lead      int64
	members   []transferMember
	deletions []memberIdentity
	exclude   map[int64]bool
	teleport  bool
	placement PhysicsPlacementPolicy
	transform p.Pose
}

type transferMember struct {
	id                   int64
	entity               Entity
	lifetime, generation uint64
	from, to             p.Pose
}

// A failed prepare cleans up its own partial work. Commit cannot fail or
// invoke gameplay callbacks. Notifications wait until all state is visible.
type transferStage struct {
	validate func() error
	rollback func() error
	commit   func()
	after    func()
}

type transferStages []transferStage

func (stages transferStages) rollback() error {
	var err error
	for i := len(stages) - 1; i >= 0; i-- {
		if undo := stages[i].rollback; undo != nil {
			err = errors.Join(err, undo())
		}
	}
	return err
}

func (stages transferStages) validate() error {
	for _, stage := range stages {
		if stage.validate != nil {
			if err := stage.validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (stages transferStages) commit() {
	for _, stage := range stages {
		if stage.commit != nil {
			stage.commit()
		}
	}
}

func (stages transferStages) after() {
	for _, stage := range stages {
		if stage.after != nil {
			stage.after()
		}
	}
}
