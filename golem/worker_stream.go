package golem

import (
	"runtime"
	"sync"

	golemnet "github.com/demiurgos-hub/golem-engine/golem/net"
)

// A steady stream recipient has one fully validated batch and no other
// replication sends for this tick. Only the immutable slab and the physical
// session go to the helper. All entity access stays on the Worker goroutine.
type streamJob struct {
	session  *Session
	from, to int
	replicas replicaStreamChunk
}

type workerStreamPass struct {
	checkStamp bool
	jobs       []streamJob
	reasons    []replicaReason
	slab       *tickSlab
	stats      eventualStateSendStats
	flushed    int
	done       sync.WaitGroup
	lanes      [2]submissionLane
	extra      golemnet.StreamWakes
}

type submissionLane struct {
	frames   int
	writes   int
	err      error
	replicas replicaStreamBatch
}

func (p *workerStreamPass) add(slab *tickSlab, s *Session, from, to int) *streamJob {
	p.slab = slab
	p.jobs = append(p.jobs, streamJob{session: s, from: from, to: to})
	return &p.jobs[len(p.jobs)-1]
}

// cancel returns references not handed to sessions on a failed pass.
func (p *workerStreamPass) cancel() {
	if len(p.jobs) != 0 {
		p.slab.ReleaseN(int32(len(p.jobs)))
		p.reset()
	}
}

func (p *workerStreamPass) reset() {
	clear(p.jobs)
	p.jobs, p.slab = p.jobs[:0], nil
}

// Each session has exactly one job. Each lane owns its notifications and
// counters until the join. Keep the two contiguous ranges on the same slab.
func (p *workerStreamPass) submit(lane *submissionLane, wakes *golemnet.StreamWakes, jobs []streamJob) {
	defer p.done.Done()
	// Keep hot counters local so the helpers never contend on the result cache line.
	var result submissionLane
	wakes.UntilFlush = true
	for i, job := range jobs {
		batch := p.slab.frames[job.from:job.to]
		if err := wakes.SendSlabBatchPrevalidated(job.session, p.slab.buf, batch, p.slab, p.checkStamp); err != nil {
			if isDisconnectedSessionSend(err) {
				continue
			}
			p.slab.ReleaseN(int32(len(jobs) - i - 1))
			result.err = err
			break
		}
		result.frames += len(batch)
		result.writes++
		result.replicas.addChunk(&job.replicas)
	}
	*lane = result
}

// publishWithStreams waits for every validated batch to reach its session's
// FIFO before waking writers, publishing departures or timing the tick.
func (w *Worker) publishWithStreams() (err error) {
	p := &w.streamPass
	n := len(p.jobs)
	if n == 0 {
		return w.publish()
	}
	lanes := 1
	if n >= 256 && runtime.GOMAXPROCS(0) >= 4 {
		lanes = 2
	}
	p.done.Add(lanes)
	go p.submit(&p.lanes[0], &w.streamWakes, p.jobs[:n/lanes])
	if lanes == 2 {
		go p.submit(&p.lanes[1], &p.extra, p.jobs[n/2:])
	}
	defer func() {
		p.done.Wait()
		p.reset()
		if lanes == 2 {
			p.extra.Flush()
		}
		for i := range lanes {
			lane := &p.lanes[i]
			lane.replicas.commit(w.Server)
			p.stats.streamBatchedFrames += lane.frames
			p.stats.streamWireMsgs += lane.writes
			if lane.err != nil {
				err = lane.err
			}
		}
		if err == nil {
			w.storeReplicationSnapshot(p.stats.streamBatchedFrames, p.stats.streamWireMsgs, 0, 0, p.flushed)
		}
	}()
	return w.publish()
}

// After UpdateGrid the interest pass uses cached positions and membership.
// The tick goroutine can encode the same frame's dirty fields concurrently.
// This helper takes over the interest lock and releases it after the diff.
// The join must precede all reads of the spans, even on a failed flush.
type workerDiffPass struct {
	slots    int
	ready    sync.WaitGroup
	arrivals map[int64]map[int64]uint64
}

// takeArrivals joins a concurrent stream diff or consumes a synchronous diff.
func (p *workerDiffPass) takeArrivals() map[int64]map[int64]uint64 {
	if p == nil {
		return nil
	}
	p.ready.Wait()
	arrivals := p.arrivals
	p.arrivals = nil
	return arrivals
}

func (w *Worker) computeStreamDiff(hasArrivals bool) {
	defer w.diffPass.ready.Done()
	defer w.endInterestPass(nil)
	w.interest.ComputeDiffsInto(&w.diffArena, nil)
	if hasArrivals {
		w.diffPass.arrivals = w.reconcileArrivalsLocked()
	}
}
