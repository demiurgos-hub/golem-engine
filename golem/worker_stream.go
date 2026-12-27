package golem

import "sync"

// A steady stream recipient has one fully validated batch and no other
// replication sends for this tick. Only the immutable slab and the physical
// session go to the helper. All entity access stays on the Worker goroutine.
type streamJob struct {
	session  *Session
	from, to int
}

type workerStreamPass struct {
	jobs    []streamJob
	slab    *tickSlab
	stats   eventualStateSendStats
	flushed int
	done    sync.WaitGroup
	err     error
}

func (p *workerStreamPass) add(slab *tickSlab, s *Session, from, to int) {
	p.slab = slab
	p.jobs = append(p.jobs, streamJob{s, from, to})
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

func (w *Worker) queueStreams() {
	p := &w.streamPass
	defer p.done.Done()
	p.err = nil
	for i, job := range p.jobs {
		batch := p.slab.frames[job.from:job.to]
		if err := w.streamWakes.SendSlabBatchPrevalidated(job.session, p.slab.buf, batch, p.slab, false); err != nil {
			if isDisconnectedSessionSend(err) {
				continue
			}
			p.slab.ReleaseN(int32(len(p.jobs) - i - 1))
			p.err = err
			break
		}
		p.stats.streamBatchedFrames += len(batch)
		p.stats.streamWireMsgs++
	}
	p.reset()
}

// publishWithStreams joins both tasks before releasing the execution slot,
// measuring the tick or exposing any of the collected writer notifications.
func (w *Worker) publishWithStreams() (err error) {
	p := &w.streamPass
	if len(p.jobs) == 0 {
		return w.publish()
	}
	p.done.Add(1)
	go w.queueStreams()
	defer func() {
		p.done.Wait()
		if p.err != nil {
			err = p.err
			return
		}
		w.storeReplicationSnapshot(p.stats.streamBatchedFrames, p.stats.streamWireMsgs, 0, 0, p.flushed)
	}()
	return w.publish()
}

// After UpdateGrid the interest pass uses cached positions and membership.
// The tick goroutine can encode the same frame's dirty fields concurrently.
// This helper takes over the interest lock and releases it after the diff.
// The join must precede all reads of the spans, even on a failed flush.
type workerDiffPass struct {
	ready    sync.WaitGroup
	arrivals map[int64]map[int64]uint64
}

func (w *Worker) computeStreamDiff(hasArrivals bool) {
	defer w.diffPass.ready.Done()
	defer w.endInterestPass()
	w.interest.ComputeDiffsInto(&w.diffArena, nil)
	if hasArrivals {
		w.diffPass.arrivals = w.reconcileArrivalsLocked()
	}
}
