package collisioncp

import (
	"errors"
	"reflect"

	cp "github.com/jakecoffman/cp/v2"
)

// cp v2.4.0 exposes no integration callback getters, idle/bias setters or
// sleeping-component registration. Resolve fields by name and exact type,
// never by layout offsets. Only freshly reconstructed bodies and their
// destination sleep list are written, between steps on the owning tick.
func nativeField[T any](object any, name string) *T {
	v := reflect.ValueOf(object).Elem().FieldByName(name)
	if !v.IsValid() || !v.CanAddr() || v.Type() != reflect.TypeFor[T]() {
		return nil
	}
	return (*T)(v.Addr().UnsafePointer())
}

func transferReady(s *cp.Space) error {
	if !spaceLockedKnown || spaceLocked(s) {
		return errors.New("collisioncp: space busy")
	}
	v := reflect.ValueOf(s).Elem()
	pending := v.FieldByName("postStepCallbacks")
	handlers := v.FieldByName("collisionHandlers")
	if !pending.IsValid() || !handlers.IsValid() || handlers.IsNil() || pending.Len() != 0 ||
		!handlers.Elem().FieldByName("entries").IsValid() || handlers.Elem().FieldByName("entries").Uint() != 0 ||
		nativeField[[]*cp.Body](s, "sleepingComponents") == nil {
		return errors.New("collisioncp: unsupported native space callbacks or state")
	}
	return nil
}

func checkIntegration(body *cp.Body) error {
	v := reflect.ValueOf(body).Elem()
	vel, pos := v.FieldByName("velocity_func"), v.FieldByName("position_func")
	if !vel.IsValid() || !pos.IsValid() || vel.Pointer() != reflect.ValueOf(cp.BodyUpdateVelocity).Pointer() ||
		pos.Pointer() != reflect.ValueOf(cp.BodyUpdatePosition).Pointer() ||
		nativeField[float64](body, "sleepingIdleTime") == nil ||
		nativeField[cp.Vector](body, "v_bias") == nil || nativeField[float64](body, "w_bias") == nil {
		return errors.New("collisioncp: unsupported native integration callback or state")
	}
	return nil
}

// AddShape and AddConstraint wake endpoints. Restore activation only after
// both passes, using new local sleep roots, with no external contact links.
func restoreSleep(s *cp.Space, bodies []stagedBody) {
	roots := make(map[int]*cp.Body)
	for _, item := range bodies {
		b, r := item.body, item.record
		*nativeField[float64](b, "sleepingIdleTime") = r.idle
		*nativeField[cp.Vector](b, "v_bias") = r.bias
		*nativeField[float64](b, "w_bias") = r.angularBias
		if !r.sleeping {
			continue
		}
		root := roots[r.island]
		if root == nil {
			root = b
			roots[r.island] = root
			list := nativeField[[]*cp.Body](s, "sleepingComponents")
			*list = append(*list, root)
		}
		root.ComponentAdd(b)
		s.Deactivate(b)
	}
}
