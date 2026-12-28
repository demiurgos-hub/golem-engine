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
	ptr := reflect.ValueOf(object)
	if ptr.Kind() != reflect.Pointer || ptr.IsNil() || ptr.Elem().Kind() != reflect.Struct {
		return nil
	}
	field, ok := ptr.Elem().Type().FieldByName(name)
	if !ok || len(field.Index) != 1 || field.Type != reflect.TypeFor[T]() {
		return nil
	}
	v := ptr.Elem().Field(field.Index[0])
	return (*T)(v.Addr().UnsafePointer())
}

func transferReady(s *cp.Space) error {
	if !spaceLockedKnown || spaceLocked(s) {
		return errors.New("collisioncp: space busy")
	}
	pending := nativeField[[]*cp.PostStepCallback](s, "postStepCallbacks")
	handlers := nativeField[*cp.HashSet[*cp.CollisionHandler, *cp.CollisionHandler]](s, "collisionHandlers")
	if pending == nil || len(*pending) != 0 || handlers == nil || *handlers == nil || (*handlers).Count() != 0 ||
		nativeField[[]*cp.Body](s, "sleepingComponents") == nil {
		return errors.New("collisioncp: unsupported native space callbacks or state")
	}
	return nil
}

func checkIntegration(body *cp.Body) error {
	vel := nativeField[cp.BodyVelocityFunc](body, "velocity_func")
	pos := nativeField[cp.BodyPositionFunc](body, "position_func")
	if vel == nil || pos == nil || reflect.ValueOf(*vel).Pointer() != reflect.ValueOf(cp.BodyUpdateVelocity).Pointer() ||
		reflect.ValueOf(*pos).Pointer() != reflect.ValueOf(cp.BodyUpdatePosition).Pointer() ||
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
