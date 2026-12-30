package golem

import (
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/collision"
	"github.com/demiurgos-hub/golem-engine/golem/collision3d"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// The adapters are independent Go modules. A backend with no capture API
// cannot distinguish an unregistered entity from a body that would be lost.
func (w *Worker) validateBackend(backend any) error {
	missing := func(capability string) error {
		return fmt.Errorf("golem: Worker %d backend %T lacks %s for partitioning: %w; update the backend module", w.id, backend, capability, p.ErrUnsupported)
	}
	switch backend.(type) {
	case collision.Backend:
		if _, ok := backend.(collision.WorkerBackend); !ok {
			return missing("2D assembly transfer (WorkerComponent, WorkerPose, ProjectBody and PrepareTransfer). Legacy CaptureBody, ShapeFor or LandingTest alone are insufficient")
		}
	case collision3d.Backend:
		if _, ok := backend.(interface {
			ShapeFor(int64) (collision3d.Shape, uint32, uint32, bool, bool)
			LandingTest(int64) func(collision3d.Backend, collision3d.Vec3, float64) bool
		}); !ok {
			return missing("3D shape capture and placement checks (ShapeFor and LandingTest)")
		}
	case p.World:
		if _, ok := backend.(p.PlacementValidator); !ok {
			return missing("3D placement checks (ValidatePlacement)")
		}
		if _, ok := backend.(p.AssemblyWorld); !ok {
			return missing("physics3d.AssemblyWorld (JointComponent, CaptureReplica, ImportBody, CorrectBody, CaptureAssembly, ImportAssembly and ValidateAssemblyPlacement)")
		}
		if _, ok := backend.(assemblyParkingWorld); !ok {
			return missing("ParkAssembly and ResumeAssembly")
		}
		if _, controllers := backend.(p.CharacterControllerReader); controllers {
			if _, ok := backend.(assemblySupportWorld); !ok {
				return missing("controller landing support (RefreshAssemblySupport)")
			}
		}
	}
	return nil
}

func (w *Worker) validateBackends() error {
	rt := &w.space0
	for _, backend := range []any{rt.collision, rt.collision3D, layersBackendOf(rt), layers3DBackendOf(rt), physicsWorldOf(rt)} {
		if err := w.validateBackend(backend); err != nil {
			return err
		}
		w.guardPlanarTeleports(backend)
	}
	return nil
}

// Run reports configuration errors before starting any Worker. Once running,
// the legacy setters have no error return, so use their existing fail-fast
// convention and leave the installed backend unchanged.
func (s *Server) checkLiveBackend(backend any) {
	if !s.Partitioned() {
		s.worker.guardPlanarTeleports(backend)
		return
	}
	s.requireLocal()
	s.lifeMu.Lock()
	created := s.life == lifecycleCreated
	s.lifeMu.Unlock()
	if !created {
		if err := s.worker.validateBackend(backend); err != nil {
			panic(err)
		}
	}
	s.worker.guardPlanarTeleports(backend)
}
