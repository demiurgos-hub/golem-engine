package codegen

import "testing"

func TestWorkerReplyGeneratedConsumers(t *testing.T) {
	dir := t.TempDir()
	writeGoConsumerModule(t, dir, "workerreplyconsumer")
	workerProjectInputs(t, dir, workerProject)
	workerReplyInputs(t, dir)
	if err := Bake(dir); err != nil {
		t.Fatal(err)
	}
	writeConsumerFile(t, dir, "out/server/worker_reply_test.go", goWorkerReplyContract)
	testWorkerConsumer(t, dir)
}

const goWorkerReplyContract = `package generated_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/demiurgos-hub/golem-engine/golem"
	. "workerreplyconsumer/out/server"
)

func trade() RequestTradeWorkerCommand {
	return RequestTradeWorkerCommand{
		RequesterID: 45, Raw: []byte{1},
		Bag: Bag{Sample: Leaf{Raw: []byte{2}}, Items: []Leaf{{
			Chunks: [][]byte{nil, {}, {3}}, Scores: []int64{4},
		}}},
	}
}

func mutate(buf []byte, bag Bag) {
	buf[0]++
	bag.Sample.Raw[0]++
	bag.Items[0].Chunks[2][0]++
	bag.Items[0].Scores[0]++
	bag.Items[0] = Leaf{}
}

func TestReplies(t *testing.T) {
	s, rt := NewServer(golem.ServerConfig{TickRate:120})
	src, dst := NewSyncedPlayer(0,0), NewSyncedPlayer(1,1)
	if err := s.CreateEntity(src); err != nil { t.Fatal(err) }
	if err := s.CreateEntity(dst); err != nil { t.Fatal(err) }
	sid, id := src.EntityID(), dst.EntityID()
	router := rt.WorkerCommands
	reused := trade()
	trades, pings, lookups := 0, 0, 0
	router.OnRequestTrade(func(from golem.WorkerID, player *SyncedPlayer, cmd RequestTradeWorkerCommand) (RequestTradeWorkerReply, error) {
		if from != 0 || player != dst || !reflect.DeepEqual(cmd, trade()) {
			t.Errorf("trade origin, target or ownership: %d %p %+v", from, player, cmd)
		}
		trades++
		return RequestTradeWorkerReply{Accepted:true, Receipt:reused.Raw, Bag:reused.Bag}, nil
	})
	router.OnPing(func(from golem.WorkerID, cmd PingWorkerCommand) (PingWorkerReply, error) {
		pings++
		return PingWorkerReply{}, nil
	})
	rejected := errors.New("handler refused")
	router.OnLookup(func(from golem.WorkerID, target golem.Entity, cmd LookupWorkerCommand) (LookupWorkerReply, error) {
		if target != dst { t.Error("wrong generic target") }
		lookups++
		return LookupWorkerReply{}, rejected
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var ordinary, following RequestTradeWorkerReply
	completed := 0
	submitted := false
	s.OnTick(func(float64, *golem.Server) {
		if submitted {
			if completed == 4 && trades == 3 && pings == 1 && lookups == 1 { cancel() }
			return
		}
		submitted = true
		check := func(err error) {
			if err != nil { t.Errorf("admission: %v", err); cancel() }
		}
		cmd := trade()
		check(router.RequestTrade(ctx, id, cmd, func(reply RequestTradeWorkerReply, err error) {
			if err != nil { t.Error(err) }
			ordinary = reply
			completed++
		}))
		check(router.RequestTradeFrom(ctx, sid, id, cmd, func(w *golem.Worker, entity golem.Entity, reply RequestTradeWorkerReply, err error) {
			if w != s.Worker() || entity != src || err != nil { t.Errorf("source: %p %p %v", w, entity, err) }
			following = reply
			completed++
		}))
		check(router.SendRequestTrade(id, cmd))
		mutate(cmd.Raw, cmd.Bag)
		check(router.RequestPingFrom(ctx, sid, 0, PingWorkerCommand{}, func(w *golem.Worker, entity golem.Entity, reply PingWorkerReply, err error) {
			if w != s.Worker() || entity != src || err != nil { t.Errorf("ping: %p %p %v", w, entity, err) }
			completed++
		}))
		check(router.RequestLookup(ctx, id, LookupWorkerCommand{}, func(reply LookupWorkerReply, err error) {
			if !errors.Is(err, rejected) { t.Errorf("handler error: %v", err) }
			completed++
		}))
		if completed != 0 || trades != 0 || pings != 0 || lookups != 0 { t.Error("inline handler or completion") }
	})
	if err := s.Run(ctx); !errors.Is(err, context.Canceled) { t.Fatal(err) }
	if completed != 4 || trades != 3 || pings != 1 || lookups != 1 || s.WorkerMessagingStats().PendingReplies != 0 {
		t.Fatalf("callbacks %d handlers %d/%d/%d stats %+v", completed, trades, pings, lookups, s.WorkerMessagingStats())
	}
	mutate(reused.Raw, reused.Bag)
	fresh := trade()
	want := RequestTradeWorkerReply{Accepted:true, Receipt:fresh.Raw, Bag:fresh.Bag}
	if !reflect.DeepEqual(ordinary, want) || !reflect.DeepEqual(following, want) {
		t.Fatalf("handler mutation escaped: %+v %+v", ordinary, following)
	}
	mutate(ordinary.Receipt, ordinary.Bag)
	if !reflect.DeepEqual(following, want) { t.Fatal("reply deliveries shared backing storage") }
}
`
