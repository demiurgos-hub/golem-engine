package golem

type inheritedSubscription struct {
	id         int64
	generation uint64
	peer       WorkerID
}

// A group may bring a replica from a third Worker. Let that owner adopt
// the subscription even if the group leaves its new position before the
// next publication. Otherwise the owner would never know to send an exit.
func (w *Worker) inheritSubscriptions() {
	w.footprint.inherited.Range(func(key, _ any) bool {
		w.footprint.inherited.Delete(key)
		sub := key.(inheritedSubscription)
		if w.AuthorityGeneration(sub.id) == sub.generation {
			w.trackSubscription(sub)
		}
		return true
	})
}

func (w *Worker) trackSubscription(sub inheritedSubscription) {
	pub := w.published[sub.id]
	if pub == nil {
		pub = &publication{generation: sub.generation}
		w.published[sub.id] = pub
	}
	pub.peers.set(sub.peer, true)
	pub.retry.set(sub.peer, true)
}

// Capture the part of a moving group's surroundings beyond the destination's
// normal border. The source exports only immutable samples
// for third-party entities, never another owner's registry or physics state.
func (tx *workerTransfer) captureSurroundings() ([]*sample, error) {
	src, dst := tx.src, tx.dst
	if src == dst || len(tx.members) == 1 {
		return nil, nil
	}
	var outside []Point
	for _, m := range tx.members {
		q := m.point()
		if owner, ok := dst.partition.Locate(q); ok && owner != dst.id {
			outside = append(outside, q)
		}
	}
	if len(outside) == 0 {
		return nil, nil
	}
	margin := dst.partition.margin
	var seeds []*sample
	src.scratch = src.reg.AppendAll(src.scratch[:0])
	defer clear(src.scratch)
	for _, e := range src.scratch {
		id := e.EntityID()
		if tx.exclude[id] || e.IsGlobal() {
			continue
		}
		q := entityPoint(e)
		if r, ok := e.(*replica); ok {
			q = r.sample.Position
		}
		if dst.partition.sees(dst.id, q) {
			continue
		}
		for _, center := range outside {
			d := center.sub(q)
			if d.dot(d) > margin*margin {
				continue
			}
			if r, ok := e.(*replica); ok {
				if !r.revoked.Load() && r.sample.Authority != dst.id {
					// The destination decides which viewers still need the reset.
					seed := r.sample
					if r.timed != nil {
						seed = r.timed
					}
					seeds = append(seeds, seed)
				}
			} else {
				s, err := src.capture(e, src.AuthorityGeneration(id), nil)
				if err != nil {
					return nil, err
				}
				seeds = append(seeds, s)
			}
			break
		}
	}
	return seeds, nil
}

func (tx *workerTransfer) installSurroundings(seeds []*sample) error {
	dst := tx.dst
	for _, s := range seeds {
		a := dst.gateway.authority(s.ID)
		if a.worker == nil || a.worker == dst || a.generation != s.Generation {
			continue
		}
		if err := dst.acceptSample(s, a.revoked); err != nil {
			return err
		}
		r := dst.replicas[s.ID]
		if r == nil || r.sample.Generation != s.Generation {
			continue
		}
		sub := inheritedSubscription{s.ID, s.Generation, dst.id}
		{
			// A previously queued exit can have a higher sequence than
			// the borrowed baseline. It predates the new coverage.
			r.ignoreExitsThrough = a.worker.footprint.publishing.Load()
			a.worker.footprint.inherited.Store(sub, struct{}{})
		}
	}
	return nil
}
