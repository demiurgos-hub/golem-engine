package box3d

import (
	"fmt"
	"testing"

	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// BenchmarkPosedSensors measures one tick of a world whose bodies gameplay
// places: 1500 kinematic hit bodies on a 12 m grid over static ground, 1000 of
// them carrying a 20 m detection sphere, a third of all bodies moved per tick.
// It times the pose writes and the contact report: by frames, by sensor
// evaluation, and by sensor evaluation with the detection spheres unlisted,
// each with one and four workers.
func BenchmarkPosedSensors(b *testing.B) {
	for _, cadence := range []string{"frames", "sensors", "unlisted"} {
		for _, workers := range []uint32{1, 4} {
			b.Run(fmt.Sprintf("%s/workers=%d", cadence, workers), func(b *testing.B) {
				benchmarkPosedSensors(b, cadence != "frames", cadence == "unlisted", workers)
			})
		}
	}
}

func benchmarkPosedSensors(b *testing.B, evaluate, unlisted bool, workers uint32) {
	const (
		beings  = 1500
		sensors = 1000
		side    = 39
		spacing = 12
	)
	config := p.DefaultConfig()
	config.Gravity, config.Continuous, config.Substeps, config.Workers = p.Vec3{}, false, 1, workers
	w, err := New(config)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = w.Close() })
	f := &posedFixture{t: b, w: w, evaluate: evaluate, unlisted: unlisted}
	f.hit, err = w.CreateShape(p.ShapeDesc{Kind: p.Capsule, Radius: .5, PointA: p.Vec3{Y: .5}, PointB: p.Vec3{Y: 1.5}})
	f.must(err)
	ground, err := w.CreateShape(p.ShapeDesc{Kind: p.Box, HalfExtents: p.Vec3{X: 6, Y: .5, Z: 6}})
	f.must(err)
	for i := range side * side {
		desc := p.DefaultBody(p.Static)
		desc.Pose.Position = p.Vec3{X: float32(i%side) * spacing, Y: -.5, Z: float32(i/side) * spacing}
		body, err := w.CreateBody(desc)
		f.must(err)
		_, err = w.CreateCollider(p.DefaultCollider(body, ground))
		f.must(err)
	}
	detection := f.sphere(20)
	bodies := make([]p.BodyHandle, beings)
	home := make([]p.Vec3, beings)
	for i := range bodies {
		home[i] = p.Vec3{X: float32(i%side) * spacing, Z: float32(i/side) * spacing}
		bodies[i], _ = f.being(int64(i+1), home[i].X, home[i].Z)
		if i < sensors {
			f.sensor(bodies[i], int64(i+1), detection)
		}
	}
	tick := func(n int) int {
		for i := n % 3; i < beings; i += 3 {
			pose := p.Identity()
			pose.Position = home[i]
			pose.Position.X += float32(n%40) * .1
			f.must(w.SetPose(bodies[i], pose))
		}
		return len(f.step())
	}
	for n := range 120 {
		tick(n)
	}
	b.ReportAllocs()
	b.ResetTimer()
	events := 0
	for n := range b.N {
		events += tick(n + 120)
	}
	b.ReportMetric(float64(events)/float64(b.N), "events/tick")
}
