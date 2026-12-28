package golem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func cpuMask(ids ...int) (mask unix.CPUSet) {
	for _, id := range ids {
		mask.Set(id)
	}
	return
}

func TestWorkerCorePlan(t *testing.T) {
	// Non-contiguous CPU IDs, two siblings and an inaccessible sibling.
	mask := cpuMask(2, 4, 8, 10, 14, 16, 20)
	sibling := func(id int) (string, error) { return fmt.Sprint(id % 12), nil }
	for _, tc := range []struct {
		ids, want  []int
		background unix.CPUSet
	}{
		{nil, []int{2, 8}, cpuMask(4, 10, 16)},
		{[]int{16, 10}, []int{16, 10}, cpuMask(2, 8, 14, 20)},
	} {
		ids, bg, err := workerCorePlan(mask, 2, tc.ids, sibling)
		if err != nil || !slices.Equal(ids, tc.want) || bg != tc.background {
			t.Fatalf("%v: %v %v %v", tc.ids, ids, bg, err)
		}
	}
	for _, ids := range [][]int{{4}, {4, 4}, {2, 14}, {-1, 4}, {2, 33}} {
		if _, _, err := workerCorePlan(mask, 2, ids, sibling); err == nil {
			t.Errorf("accepted %v", ids)
		}
	}
	if _, _, err := workerCorePlan(mask, 4, nil, sibling); err == nil {
		t.Error("no background core")
	}
	if _, _, err := workerCorePlan(mask, 1, nil, func(int) (string, error) { return "", os.ErrNotExist }); err == nil {
		t.Error("missing topology")
	}
}

func TestWorkerCoreAffinity(t *testing.T) {
	// Exercise real process-wide placement without changing the test runner.
	const child = "GOLEM_TEST_AFFINITY_CHILD"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkerCoreAffinity$", "-test.v")
		// Leave room for both Workers and background execution, including
		// on hosts where the default would trigger automatic fallback.
		cmd.Env = append(os.Environ(), child+"=1", "GOMAXPROCS=3")
		out, err := cmd.CombinedOutput()
		t.Log(string(out))
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	var allowed unix.CPUSet
	if err := unix.SchedGetaffinity(0, &allowed); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{1, 2} {
		ids, bg, err := workerCorePlan(allowed, n, nil, siblingGroup)
		if err != nil {
			t.Logf("skipping %d Workers: %v", n, err)
			continue
		}
		if err := unix.SchedSetaffinity(0, &allowed); err != nil {
			t.Skip(err)
		}
		cfg := ServerConfig{TickRate: 120, CellSize: 10, DedicatedWorkerCores: true}
		var srv *Server
		if n == 1 {
			srv = NewServer(cfg)
		} else {
			slices.Reverse(ids)
			cfg.WorkerCPUs = slices.Clone(ids)
			part := threeRegions()
			part.Sites = part.Sites[:n]
			srv, err = NewPartitionedServer(cfg, part)
			if err != nil {
				t.Fatal(err)
			}
			cfg.WorkerCPUs[0] = -1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		type sample struct {
			id, tid int
			mask    unix.CPUSet
			err     error
		}
		samples := make(chan sample, 3*n)
		for i, w := range srv.Workers() {
			w.OnTickStart(func(tick uint64) {
				if tick > 3 {
					return
				}
				s := sample{id: i, tid: unix.Gettid()}
				s.err = unix.SchedGetaffinity(0, &s.mask)
				samples <- s
			})
		}
		done := make(chan error, 1)
		go func() { done <- srv.Run(ctx) }()
		tids := make(map[int]int)
		for range 3 * n {
			select {
			case s := <-samples:
				if s.err != nil || s.mask != cpuMask(ids[s.id]) || (tids[s.id] != 0 && tids[s.id] != s.tid) {
					t.Errorf("unexpected tick affinity: %+v", s)
				}
				tids[s.id] = s.tid
			case err := <-done:
				cancel()
				t.Fatalf("stopped early: %v", err)
			}
		}
		// Creating more runtime threads must not put background work on a Worker.
		for range 4 {
			go func() {
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				var mask unix.CPUSet
				err := unix.SchedGetaffinity(0, &mask)
				samples <- sample{mask: mask, err: err}
			}()
		}
		for range 4 {
			if s := <-samples; s.err != nil || s.mask != bg {
				t.Errorf("unexpected background affinity: %+v", s)
			}
		}
		if other, err := dedicateWorkerCores(1, nil); err == nil {
			other.release()
			t.Error("second placement succeeded")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := changeThreadMasks(allowed, allowed); err != nil {
			t.Fatalf("after shutdown: %v", err)
		}
	}
	// A failed request must run normally and release the lease.
	srv := NewServer(ServerConfig{TickRate: 120, WorkerCPUs: []int{-1}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	srv.OnTickStart(func(uint64) { cancel() })
	if err := srv.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if !workerCoreLease.TryLock() {
		t.Fatal("leaked lease")
	}
	workerCoreLease.Unlock()
	if err := changeThreadMasks(allowed, allowed); err != nil {
		t.Fatal(err)
	}
}
