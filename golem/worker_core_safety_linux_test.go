package golem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWorkerCoreCapacity(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		cores, siblings, workers, procs, bg int
		fixed, want                         bool
	}{
		{"SMT quota fits", 12, 2, 4, 16, 16, false, true},
		{"SMT would shrink", 12, 2, 4, 17, 16, false, false},
		{"SMT fixed", 12, 2, 4, 20, 16, true, true},
		{"no SMT quota fits", 8, 1, 2, 6, 6, false, true},
		{"no SMT would shrink", 8, 1, 2, 8, 6, false, false},
		{"no SMT fixed", 8, 1, 2, 8, 6, true, true},
		{"one background slot", 3, 1, 2, 3, 1, true, true},
		{"no background slot", 8, 1, 2, 2, 6, true, false},
		{"too few slots", 8, 2, 4, 3, 8, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var allowed unix.CPUSet
			for i := range tc.cores * tc.siblings {
				allowed.Set(i)
			}
			ids, bg, err := workerCorePlan(allowed, tc.workers, nil, func(cpu int) (string, error) {
				return strconv.Itoa(cpu % tc.cores), nil
			})
			if err != nil || bg.Count() != tc.bg {
				t.Fatalf("plan %v, background %d, err %v", ids, bg.Count(), err)
			}
			for _, id := range ids {
				for i := range tc.siblings {
					if bg.IsSet(id + i*tc.cores) {
						t.Fatalf("background includes sibling of CPU %d", id)
					}
				}
			}
			err = workerCoreCapacity(tc.workers, bg.Count(), tc.procs, tc.fixed)
			if (err == nil) != tc.want {
				t.Fatalf("want placement=%v, got %v", tc.want, err)
			}
		})
	}
}

func TestWorkerCoreUpdateSettings(t *testing.T) {
	for _, tc := range []struct {
		defaults, launch string
		disabled         bool
	}{
		{"", "", false},
		{"", "containermaxprocs=0", false},
		{"updatemaxprocs=0", "", true},
		{"updatemaxprocs=0", "updatemaxprocs=1", false},
		{"", "updatemaxprocs=0,updatemaxprocs=1", false},
		{"", "updatemaxprocs=1,updatemaxprocs=0", true},
		{"", "xupdatemaxprocs=0,updatemaxprocs=bad", false},
	} {
		if got := workerUpdatesDisabled(tc.defaults, tc.launch); got != tc.disabled {
			t.Errorf("%+v: disabled=%v", tc, got)
		}
	}
}

func TestWorkerCoreRuntimePolicy(t *testing.T) {
	const child = "GOLEM_TEST_WORKER_CORE_POLICY"
	var allowed unix.CPUSet
	if err := unix.SchedGetaffinity(0, &allowed); err != nil {
		t.Fatal(err)
	}
	ids, bg, err := workerCorePlan(allowed, 1, nil, siblingGroup)
	if err != nil {
		t.Skip(err)
	}
	mode := os.Getenv(child)
	if mode == "" {
		for _, tc := range []struct{ mode, procs, update string }{
			{"auto", "", "1"},
			{"fixed", strconv.Itoa(allowed.Count()), "1"},
			{"disabled", "", "0"},
			{"insufficient", "1", "1"},
		} {
			t.Run(tc.mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkerCoreRuntimePolicy$", "-test.v")
				cmd.Env = append(os.Environ(), child+"="+tc.mode, "GOMAXPROCS="+tc.procs,
					"GODEBUG=containermaxprocs=0,updatemaxprocs="+tc.update)
				out, err := cmd.CombinedOutput()
				t.Log(string(out))
				if err != nil {
					t.Fatal(err)
				}
			})
		}
		return
	}
	// testing.runTests fixes GOMAXPROCS even when the process started
	// without it. Restore the runtime policy only in these isolated children.
	if mode == "auto" || mode == "disabled" {
		runtime.SetDefaultGOMAXPROCS()
	}
	procs := runtime.GOMAXPROCS(0)
	if mode == "auto" {
		// Runtime settings cannot be fixed by mutating the environment later.
		t.Setenv("GOMAXPROCS", strconv.Itoa(procs))
		t.Setenv("GODEBUG", "updatemaxprocs=0")
	}
	want := allowed
	if mode == "fixed" || mode == "disabled" {
		if err := unix.SchedSetaffinity(0, &allowed); err != nil {
			t.Skip(err)
		}
		want = cpuMask(ids[0])
	}
	logs := captureLog(t)
	s := NewServer(ServerConfig{TickRate: 60, WorkerCPUs: ids})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var start time.Time
	s.OnTickStart(func(tick uint64) {
		if tick == 1 {
			start = time.Now()
		}
		var got unix.CPUSet
		if err := unix.SchedGetaffinity(0, &got); err != nil || got != want || runtime.GOMAXPROCS(0) != procs {
			t.Errorf("tick %d mask %v (want %v) err %v GOMAXPROCS %d (want %d)", tick, got, want, err, runtime.GOMAXPROCS(0), procs)
			cancel()
		}
		if time.Since(start) >= 2200*time.Millisecond || mode == "insufficient" {
			cancel()
		}
	})
	if err := s.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	t.Logf("%s allowed=%d CPU=%d allowed siblings=%d background=%d GOMAXPROCS=%d elapsed=%v ticks=%d\n%s",
		mode, allowed.Count(), ids[0], allowed.Count()-bg.Count(), bg.Count(), procs, time.Since(start), s.TickStats().Tick, logs)
	if mode == "auto" {
		for _, part := range []string{"normal scheduling", fmt.Sprintf("GOMAXPROCS=%d", procs), "GODEBUG=updatemaxprocs=0"} {
			if !strings.Contains(logs.String(), part) {
				t.Errorf("missing fallback diagnostic %q", part)
			}
		}
	}
	if err := changeThreadMasks(allowed, allowed); err != nil {
		t.Fatalf("after shutdown: %v", err)
	}
}
