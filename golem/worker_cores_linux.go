package golem

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// Affinity affects all Go runtime threads in the process. A second Server
// cannot make an independent allocation from a temporarily narrowed mask.
var workerCoreLease sync.Mutex

func siblingGroup(cpu int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", cpu))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", fmt.Errorf("missing topology for CPU %d", cpu)
	}
	return id, nil
}

func workerCorePlan(allowed unix.CPUSet, n int, explicit []int, group func(int) (string, error)) ([]int, unix.CPUSet, error) {
	var cores []int
	groups := make(map[int]string)
	seen := make(map[string]bool)
	for i := 0; i < len(allowed)*strconv.IntSize; i++ {
		if !allowed.IsSet(i) {
			continue
		}
		id, err := group(i)
		if err != nil {
			return nil, allowed, err
		}
		groups[i] = id
		if !seen[id] {
			cores = append(cores, i)
			seen[id] = true
		}
	}
	if len(cores) <= n {
		return nil, allowed, fmt.Errorf("%d Workers need at least %d allowed physical cores including background work, found %d", n, n+1, len(cores))
	}
	cpus := explicit
	if len(cpus) == 0 {
		// Spread the loops across the available core IDs rather than filling
		// one contiguous block on multi-die machines.
		cpus = make([]int, n)
		for i := range cpus {
			cpus[i] = cores[i*len(cores)/n]
		}
	}
	if len(cpus) != n {
		return nil, allowed, fmt.Errorf("got %d CPU IDs for %d Workers", len(cpus), n)
	}
	clear(seen)
	for _, cpu := range cpus {
		id, ok := groups[cpu]
		if !ok || seen[id] {
			return nil, allowed, fmt.Errorf("CPU %d is unavailable or shares a Worker core", cpu)
		}
		seen[id] = true
	}
	background := allowed
	for cpu, id := range groups {
		if seen[id] {
			background.Clear(cpu)
		}
	}
	return cpus, background, nil
}

// Go's system monitor samples its own affinity when recomputing GOMAXPROCS.
// It will see only the background mask, even while the Workers are running.
func workerCoreCapacity(workers, background, procs int, fixed bool) error {
	if procs <= workers {
		return fmt.Errorf("GOMAXPROCS=%d leaves no background capacity, need at least %d for the Worker loops and background work", procs, workers+1)
	}
	if procs > background && !fixed {
		return fmt.Errorf("only %d background logical CPUs would remain and Go may automatically reduce GOMAXPROCS=%d. Allow more CPUs or launch with GOMAXPROCS=%d or GODEBUG=updatemaxprocs=0", background, procs, procs)
	}
	return nil
}

// Only launch settings establish a fixed limit here. Later os.Setenv calls
// cannot disable the runtime's automatic updates. There is no public query
// for a programmatic override, so prefer a conservative fallback.
func workerParallelismFixed(procs int) bool {
	env, err := os.ReadFile("/proc/self/environ")
	if err != nil {
		return false
	}
	lookup := func(key string) string {
		prefix := []byte(key + "=")
		for entry := range bytes.SplitSeq(env, []byte{0}) {
			if value, ok := bytes.CutPrefix(entry, prefix); ok {
				return string(value)
			}
		}
		return ""
	}
	if n, err := strconv.ParseInt(lookup("GOMAXPROCS"), 10, 32); err == nil && n == int64(procs) {
		return true
	}
	var defaults string
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "DefaultGODEBUG" {
				defaults = setting.Value
				break
			}
		}
	}
	return workerUpdatesDisabled(defaults, lookup("GODEBUG"))
}

func workerUpdatesDisabled(defaults, launch string) bool {
	// Startup applies valid settings left to right, environment last.
	disabled := false
	for _, settings := range []string{defaults, launch} {
		for field := range strings.SplitSeq(settings, ",") {
			if value, ok := strings.CutPrefix(field, "updatemaxprocs="); ok {
				if n, err := strconv.ParseInt(value, 10, 32); err == nil {
					disabled = n == 0
				}
			}
		}
	}
	return disabled
}

// Linux affinity is per thread. New threads inherit the creator's mask.
// Check for a uniform starting mask, then repeat until a complete pass
// sees no remaining threads with the old mask. Never widen a custom mask.
func changeThreadMasks(from, to unix.CPUSet) error {
	var firstErr error
	for pass := 0; pass < 8; pass++ {
		entries, err := os.ReadDir("/proc/self/task")
		if err != nil {
			return err
		}
		changed := false
		for _, entry := range entries {
			tid, err := strconv.Atoi(entry.Name())
			if err != nil {
				return err
			}
			var current unix.CPUSet
			err = unix.SchedGetaffinity(tid, &current)
			if err == nil {
				switch current {
				case to:
					continue
				case from:
					err = unix.SchedSetaffinity(tid, &to)
					changed = changed || err == nil
				default:
					err = errors.New("process has existing per-thread CPU assignments")
				}
			}
			// A vanishing thread is harmless. Continue after other errors so
			// rollback still reaches every thread that can be restored.
			if err != nil && !errors.Is(err, unix.ESRCH) && firstErr == nil {
				firstErr = err
			}
		}
		if !changed {
			return firstErr
		}
	}
	return errors.New("process CPU affinity did not stabilize")
}

func dedicateWorkerCores(n int, explicit []int) (*workerThreads, error) {
	if !workerCoreLease.TryLock() {
		return nil, errors.New("another Server owns CPU placement")
	}
	var original unix.CPUSet
	if err := unix.SchedGetaffinity(0, &original); err != nil {
		workerCoreLease.Unlock()
		return nil, err
	}
	cpus, bg, err := workerCorePlan(original, n, explicit, siblingGroup)
	if err == nil {
		procs := runtime.GOMAXPROCS(0)
		background := bg.Count()
		fixed := procs > background && workerParallelismFixed(procs)
		err = workerCoreCapacity(n, background, procs, fixed)
	}
	if err == nil {
		err = changeThreadMasks(original, original)
	}
	if err != nil {
		workerCoreLease.Unlock()
		return nil, err
	}

	var wg sync.WaitGroup
	threads := &workerThreads{}
	threads.release = func() {
		for _, slot := range threads.slots {
			close(slot)
		}
		wg.Wait()
		if err := changeThreadMasks(bg, original); err != nil {
			log.Printf("golem: restoring process CPU affinity: %v", err)
		}
		workerCoreLease.Unlock()
	}
	if err := changeThreadMasks(original, bg); err != nil {
		threads.release()
		return nil, err
	}
	ready := make(chan error)
	for _, cpu := range cpus {
		slot := make(chan func())
		threads.slots = append(threads.slots, slot)
		wg.Go(func() {
			runtime.LockOSThread()
			var pin unix.CPUSet
			pin.Set(cpu)
			ready <- unix.SchedSetaffinity(0, &pin)
			if run := <-slot; run != nil {
				run()
			}
			// Never return a pinned thread to Go's scheduler. If restoring its
			// affinity fails, exiting while locked retires the thread.
			if unix.SchedSetaffinity(0, &bg) == nil {
				runtime.UnlockOSThread()
			}
		})
		if err := <-ready; err != nil {
			threads.release()
			return nil, err
		}
	}
	log.Printf("golem: dedicated Worker CPUs %v, %d background logical CPUs", cpus, bg.Count())
	return threads, nil
}
