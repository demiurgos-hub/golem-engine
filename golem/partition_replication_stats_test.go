package golem

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPartitionReplicationStats(t *testing.T) {
	workers := testWorkers(t)
	root := workers[0].gateway.root
	workers[0].tick = 40
	workers[0].storeReplicationSnapshot(7, 2, 9, 3, 5)
	workers[2].tick = 30
	workers[2].storeReplicationSnapshot(8, 3, 12, 4, 6)
	want := ReplicationStats{DeltasFlushed: 11, StreamBatchedFrames: 15, StreamWireMsgs: 5, DatagramBatchedFrames: 21, DatagramWirePayloads: 7}
	if got := root.ReplicationStats(); got != want {
		t.Fatalf("with unstarted Worker: %+v, want %+v", got, want)
	}
	driveWorker(t, workers[1])
	want.LastTick = 1
	if got := root.ReplicationStats(); got != want {
		t.Fatalf("with idle Worker: %+v, want %+v", got, want)
	}
	if got := workers[0].ReplicationStats(); got.LastTick != 40 || got.StreamWireMsgs != 2 || got.DatagramWirePayloads != 3 {
		t.Fatal("local counters changed", got)
	}
	logs := captureLog(t)
	root.logReplicationStatsLine()
	if !strings.Contains(logs.String(), "replication last_tick=1 flushed_entity_deltas=11 stream{batched_frames=15 wire_msgs=5} datagram{batched_frames=21 wire_payloads=7}") {
		t.Fatal(logs)
	}
}

type replicationLogCapture struct {
	bytes.Buffer
	cancel  context.CancelFunc
	reports int
}

func (c *replicationLogCapture) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("golem: net outbound backlog")) {
		c.reports++
		if c.reports == 2 {
			c.cancel()
		}
	}
	return c.Buffer.Write(p)
}

func TestReplicationLoggerLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name                string
		partitioned, config bool
		env                 string
	}{
		{"ordinary", false, true, ""},
		{"partitioned", true, true, ""},
		{"environment", true, false, "1"},
		{"off", true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOLEM_LOG_REPLICATION_STATS", tc.env)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			logs := &replicationLogCapture{cancel: cancel}
			cfg := ServerConfig{CellSize: 8, LogReplicationStats: tc.config, Transport: TransportWebSocket, StateUpdateLane: StateUpdateLaneStream}
			var srv *Server
			if tc.partitioned {
				var err error
				srv, err = NewPartitionedServer(cfg, threeRegions())
				if err != nil {
					t.Fatal(err)
				}
			} else {
				srv = NewServer(cfg)
			}
			if tc.partitioned && tc.config {
				httpSrv := httptest.NewServer(srv.Handler())
				defer httpSrv.Close()
				for i, w := range srv.Workers()[:2] {
					e := person(int64(i+1), float64(i*100-100))
					w.OnConnect(func(s *Session) {
						if err := w.SpawnAvatar(s, e, AvatarOptions{FOIRadius: 5}); err != nil {
							t.Error(err)
						}
					})
					w.OnTick(func(float64, *Worker) { e.bump() })
					conn := mustDialGameClient(t, "ws"+httpSrv.URL[4:])
					defer conn.CloseNow()
					waitForSessionIDs(t, srv, i+1)
				}
			}
			if !tc.config && tc.env == "" {
				srv.Workers()[0].OnTickStart(func(uint64) { cancel() })
			}
			previous := log.Writer()
			log.SetOutput(logs)
			err := srv.Run(ctx)
			log.SetOutput(previous)
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err, logs)
			}
			if !tc.config && tc.env == "" {
				if strings.Contains(logs.String(), "golem: replication") || logs.reports != 0 {
					t.Fatal(logs)
				}
				return
			}
			// Immediate and first periodic sample. Run joins the logger
			// before returning, so we can inspect its output directly.
			out := logs.String()
			if strings.Count(out, "golem: LogReplicationStats enabled") != 1 ||
				strings.Count(out, "golem: replication last_tick=") != 2 ||
				strings.Count(out, "golem: replication last_tick=0 ") > 1 ||
				strings.Count(out, "golem: net outbound backlog sessions=") != 2 {
				t.Fatal(out)
			}
			if tc.partitioned && tc.config {
				// Both sessions have a zero baseline in the initial sample.
				// Neither interval delta may be consumed by another reporter.
				if strings.Count(out, "backlog sessions=2") != 2 || strings.Count(out, " st_1s=0 ") != 2 ||
					!strings.Contains(out, "flushed_entity_deltas=2 stream{batched_frames=2 wire_msgs=2}") {
					t.Fatal(out)
				}
			}
		})
	}
}
