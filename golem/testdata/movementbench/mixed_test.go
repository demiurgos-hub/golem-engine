// Baked into the temporary server module by mixed.py.
package server

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"github.com/demiurgos-hub/golem-engine/golem"
)

func cpu() int64 {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		panic(err)
	}
	return u.Utime.Nano() + u.Stime.Nano()
}

func TestMixedMatrix(t *testing.T) {
	for _, rates := range [][2]int{{20, 60}, {60, 20}, {0, 60}, {60, 0}, {0, 0}} {
		for _, network := range []string{"immediate", "delayed", "loss", "reorder"} {
			for _, n := range []int{1, 100, 500, 1000} {
				runCase(t, n, rates[0], rates[1], network)
			}
		}
	}
}

// Capture a one-entity trace separately so client replay does not perturb
// server timing. A token covers every record in its datagram.
func runCase(t *testing.T, n, pos, rot int, network string) {
	srv, _ := NewServer(golem.ServerConfig{TickRate: 60, CellSize: 8, Transport: golem.TransportWebTransport, StateUpdateLane: golem.StateUpdateLaneDatagram, SendMovementSamples: true})
	movers := make([]*SyncedMover, n)
	for i := range movers {
		e := new(SyncedMover)
		e.ApplyState(&MoverState{EntityId: int64(65536 + i), Revision: 65536})
		movers[i] = e
		if err := srv.CreateEntity(e); err != nil {
			t.Fatal(err)
		}
	}
	delay, loss := 3, 0.
	if network == "immediate" {
		delay = 0
	}
	if network == "loss" {
		loss = 5
	}
	d := golem.NewMovementBenchAudience(srv, delay, loss, 1)
	d.Reorder = network == "reorder"
	name := fmt.Sprintf("%d-%d-%s", pos, rot, network)
	tick := 0
	if n == 1 {
		f, err := os.Create(name + ".trace")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var pending string
		d.Record = func(data []byte, batch, sample uint64) {
			arrival := tick
			if d.Reorder && tick%12 == 0 {
				arrival += 2
			}
			pending = fmt.Sprintf("%d %d %d %x", arrival, batch, sample, data)
		}
		d.Packet = func(_ uint64, delivered bool) {
			if delivered {
				fmt.Fprintln(f, pending)
			}
		}
		d.Reliable = func(data []byte) {
			if data[0] == 10 {
				_, k := binary.Uvarint(data[1:])
				fmt.Fprintf(f, "%d %d - %x\n", tick, tick, data[1+k:])
			}
		}
	}
	move := func() {
		x := float32(math.Floor(float64((tick-1)*pos)/60)+1) * 4.7 / float32(max(pos, 1))
		y := float64((tick-1)/3) * 40.5
		if rot == 60 {
			y += []float64{16.2, 32.4, 40.5}[(tick-1)%3]
		} else {
			y += 40.5
		}
		for _, e := range movers {
			if pos != 0 && (tick-1)%(60/pos) == 0 {
				e.SetPosition3D(x, 0, 0)
			}
			if rot != 0 && (tick-1)%(60/rot) == 0 {
				rotate(e, y)
			}
		}
	}
	for tick = 1; tick <= 60; tick++ {
		d.Report(60, move)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := cpu()
	bytes := 0
	d.StreamBytes = 0
	for ; tick <= 120; tick++ {
		_, b := d.Report(60, move)
		bytes += b
	}
	elapsed := cpu() - start
	runtime.ReadMemStats(&after)
	if n > 1 {
		fmt.Printf("server,%s,%d,%.2f,%d,%d,%.2f\n", name, n, float64(elapsed)/60000, bytes+d.StreamBytes, unsafe.Sizeof(SyncedMover{}), float64(after.Mallocs-before.Mallocs)/60)
	}
}
