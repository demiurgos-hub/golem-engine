package golem

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Temporary instrumentation for Linux Frontier benchmark images only.
var frontierProbe = os.Getenv("FRONTIER_PROBE")

type frontierStamp struct {
	wall   time.Time
	cpu    int64
	thread int
}
type frontierDiagnostic struct {
	points  [7]frontierStamp
	batches [20][18]int64
	n       int
}

func (w *Worker) frontierThread() func() {
	if frontierProbe != "thread" {
		return func() {}
	}
	runtime.LockOSThread()
	if err := frontierName(fmt.Sprintf("frworker%d", w.id)); err != nil {
		panic(err)
	}
	return func() { _ = frontierName("golem-server"); runtime.UnlockOSThread() }
}

func (w *Worker) frontierMark(i int) {
	if frontierProbe == "" {
		return
	}
	var clock unix.Timespec
	tid := unix.Gettid()
	if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &clock); err != nil || unix.Gettid() != tid {
		tid = -1
	}
	w.frontier.points[i] = frontierStamp{time.Now(), clock.Nano(), tid}
}

// Output one batch after the timer. Adjacent clock readings on different
// threads cannot give CPU time for the interval, so send -1 for that phase.
func (w *Worker) frontierPublish(wall time.Duration) {
	if frontierProbe == "" {
		return
	}
	w.frontierMark(6)
	d := &w.frontier
	a := d.points[0]
	row := &d.batches[d.n]
	row[0], row[1], row[2], row[3] = a.wall.UnixNano(), int64(w.tick), int64(wall), int64(a.thread)
	row[4] = int64(runtime.GOMAXPROCS(0))
	row[5] = int64(d.points[6].thread)
	for i, b := range d.points[1:] {
		row[6+i*2] = int64(b.wall.Sub(a.wall))
		row[7+i*2] = -1
		if b.thread > 0 && a.thread == b.thread {
			row[7+i*2] = b.cpu - a.cpu
		}
		a = b
	}
	d.n++
	if d.n == len(d.batches) {
		report, _ := json.Marshal(d.batches)
		log.Printf("FDT%d %s", w.id, report)
		d.n = 0
	}
}

func frontierName(s string) error {
	name, err := unix.BytePtrFromString(s)
	if err != nil {
		return err
	}
	err = unix.Prctl(unix.PR_SET_NAME, uintptr(unsafe.Pointer(name)), 0, 0, 0)
	runtime.KeepAlive(name)
	return err
}
