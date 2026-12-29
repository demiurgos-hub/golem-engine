package partition_test

import (
	"testing"
	"time"

	client "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/client"
	game "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
)

func TestRelocateRetiredView(t *testing.T) {
	for _, kind := range []c.TransportKind{c.TransportWebSocket, c.TransportWebTransport} {
		for _, mode := range []string{"temporary", "unbind", "takeover"} {
			t.Run(string(kind)+"/"+mode, func(t *testing.T) {
				s, opts, _ := splitTransport(t, kind)
				ws := s.Workers()
				src, dst := ws[0], ws[2]
				connected := make(chan int64, 2)
				for _, w := range ws {
					game.NewWorkerRuntime(w)
					w.OnConnect(func(sess *golem.Session) { connected <- sess.ID })
				}
				old := game.NewSyncedWalker(-12, 0, 0, 77, followerID)
				old.SetSteps(9)
				check(t, src.CreateEntity(old))
				check(t, dst.CreateEntity(game.NewSyncedWalker(70, 0, 0, 88, neighbourID)))
				retire := make(chan func(), 1)
				src.OnTickEnd(func(uint64, time.Duration) {
					select {
					case f := <-retire:
						f()
					default:
					}
				})
				ctx := startGame(t, s)
				for _, hash := range s.WebTransportCertificateHashes() {
					opts.ServerCertificateHashes = append(opts.ServerCertificateHashes, c.CertificateHash(hash))
				}
				_, view := connectObserver(t, ctx, opts)
				sid := receive(t, ctx, connected)
				options := golem.AvatarOptions{FOIRadius: 8}
				var secret uint32
				if mode != "temporary" {
					secret = 77
				}
				onWorker(t, ctx, src, func() {
					var err error
					if mode == "temporary" {
						err = src.AssignFOI(sid, followerID, 8, 0)
					} else {
						err = src.BindAvatar(sid, followerID, options)
					}
					if err != nil {
						t.Error(err)
					}
				})
				view.follower(t, ctx, -12, 9, secret)
				var replacement int64
				var next *splitObserver
				if mode == "takeover" {
					_, next = connectObserver(t, ctx, opts)
					replacement = receive(t, ctx, connected)
					routed := make(chan error, 1)
					onWorker(t, ctx, ws[1], func() {
						if err := ws[1].MoveSession(replacement, src.ID(), func(_ *golem.Worker, _ *golem.Session, err error) { routed <- err }); err != nil {
							routed <- err
						}
					})
					check(t, receive(t, ctx, routed))

				}
				moved := make(chan error, 1)
				// Retire after replication so the first opportunity to send exits is
				// on the distant Worker, which has no replica of the old avatar.
				retire <- func() {
					var err error
					switch mode {
					case "temporary":
						src.RemoveFOI(sid)
					case "unbind":
						err = src.UnbindAvatar(sid)
					case "takeover":
						err = src.TakeOverAvatar(sid, replacement, followerID, options)
					}
					if err == nil {
						err = src.MoveSession(sid, dst.ID(), func(w *golem.Worker, sess *golem.Session, err error) {
							if err == nil && mode == "temporary" {
								err = w.BindAvatar(sess.ID, neighbourID, options)
							}
							moved <- err
						})
					}
					if err != nil {
						moved <- err
					}
				}
				check(t, receive(t, ctx, moved))
				if v := receive(t, ctx, view.views); !v.removed {
					t.Fatalf("obsolete view %+v", v)
				}
				if next != nil {
					next.follower(t, ctx, -12, 9, 77)
				}
			})
		}
	}
}

// Use the reliable stream directly to send multiple generated commands
// in a single packet, including on WebTransport.
func TestRelocateGeneratedPacket(t *testing.T) {
	for _, kind := range []c.TransportKind{c.TransportWebSocket, c.TransportWebTransport} {
		t.Run(string(kind), func(t *testing.T) {
			s, opts, _ := splitTransport(t, kind)
			ws := s.Workers()
			src, dst := ws[0], ws[1]
			check(t, src.CreateEntity(game.NewSyncedWalker(-12, 0, 0, 0, leaderID)))
			check(t, dst.CreateEntity(game.NewSyncedWalker(12, 0, 0, 0, neighbourID)))
			connected := make(chan struct{}, 1)
			order := make(chan int, 16)
			for _, w := range ws {
				rt := game.NewWorkerRuntime(w)
				rt.Commands.BindAllHandlers(func(_ *golem.Session, err error) { t.Error(err) })
				rt.Commands.OnWalk(func(id int64, e *game.SyncedWalker, cmd *game.WalkCommand) {
					if e.EntityID() == leaderID {
						err := w.MoveSessionToEntity(id, neighbourID, func(d *golem.Worker, sess *golem.Session, err error) {
							if err == nil {
								err = d.BindAvatar(sess.ID, neighbourID, golem.AvatarOptions{FOIRadius: 8})
							}
							if err != nil || d != dst {
								t.Errorf("login %v", err)
							}
							order <- 0
						})
						if err != nil {
							t.Error(err)
						}
						return
					}
					if w != dst {
						t.Errorf("input resumed on Worker %d", w.ID())
					}
					order <- int(cmd.Direction)
				})
			}
			src.OnConnect(func(sess *golem.Session) {
				if !src.SetOwner(leaderID, sess.ID) {
					t.Error("grant failed")
				}
				connected <- struct{}{}
			})
			src.OnTick(func(float64, *golem.Worker) { time.Sleep(10 * time.Millisecond) })
			ctx := startGame(t, s)
			for _, hash := range s.WebTransportCertificateHashes() {
				opts.ServerCertificateHashes = append(opts.ServerCertificateHashes, c.CertificateHash(hash))
			}
			var channel c.ReliableMessageChannel
			var err error
			if kind == c.TransportWebSocket {
				channel, err = c.DialWebSocket(ctx, opts)
			} else {
				channel, err = c.DialWebTransport(ctx, opts)
			}
			check(t, err)
			defer channel.Close()
			channel.OnMessage(func([]byte) {})
			receive(t, ctx, connected)
			frame := func(n int) []byte { return client.BuildWalkCommand(neighbourID, float32(n)).Marshal() }
			packet := client.ClientPacket{Frames: [][]byte{client.BuildWalkCommand(leaderID, 0).Marshal(), frame(1), frame(2)}}
			check(t, channel.Send(packet.Marshal()))
			for n := 3; n <= 8; n++ {
				check(t, channel.Send((&client.ClientPacket{Frames: [][]byte{frame(n)}}).Marshal()))
			}
			for want := range 9 {
				if got := receive(t, ctx, order); got != want {
					t.Fatalf("input %d want %d", got, want)
				}
			}
		})
	}
}
