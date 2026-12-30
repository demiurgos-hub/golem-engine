package partition_test

import (
	"testing"

	client "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/client"
	game "github.com/demiurgos-hub/golem-engine/examples/partition/world2d/generated"
	"github.com/demiurgos-hub/golem-engine/golem"
	c "github.com/demiurgos-hub/golem-engine/golem-go-client"
	p "github.com/demiurgos-hub/golem-engine/golem/physics3d"
)

// The game creates the character once. A later login learns its ID
// asynchronously, even when the previous connection is still in a lobby.
func TestReconnectExistingCharacter(t *testing.T) {
	for _, kind := range []c.TransportKind{c.TransportWebSocket, c.TransportWebTransport} {
		t.Run(string(kind), func(t *testing.T) {
			s, opts, _ := splitTransport(t, kind)
			ws := s.Workers()
			ready := make(chan int64, 4)
			left := make(chan int64, 4)
			commands := make(chan int64, 4)
			for _, w := range ws {
				rt := game.NewWorkerRuntime(w)
				rt.Commands.BindAllHandlers(func(_ *golem.Session, err error) { t.Error(err) })
				rt.Commands.OnWalk(func(id int64, e *game.SyncedWalker, _ *game.WalkCommand) { e.SetSteps(e.Steps() + 1); commands <- id })
				w.OnDisconnect(func(sess *golem.Session) { left <- sess.ID })
				w.OnConnect(func(sess *golem.Session) {
					if err := w.Post(func(*golem.Server) {
						err := w.MoveSessionToEntity(sess.ID, followerID, func(dst *golem.Worker, conn *golem.Session, err error) {
							if err != nil {
								t.Error(err)
								return
							}
							view := golem.AvatarOptions{FOIRadius: 8}
							if old, ok := dst.Owner(followerID); ok {
								err = dst.TakeOverAvatar(old, conn.ID, followerID, view)
							} else {
								err = dst.BindAvatar(conn.ID, followerID, view)
							}
							if err != nil {
								t.Error(err)
								return
							}
							ready <- conn.ID
						})
						if err != nil {
							t.Error(err)
						}
					}); err != nil {
						t.Error(err)
					}
				})
			}
			check(t, ws[0].CreateEntity(game.NewSyncedWalker(-1, 0, 0, 77, followerID)))
			ctx := startGame(t, s)
			for _, hash := range s.WebTransportCertificateHashes() {
				opts.ServerCertificateHashes = append(opts.ServerCertificateHashes, c.CertificateHash(hash))
			}
			first, oldView := connectObserver(t, ctx, opts)
			firstID := receive(t, ctx, ready)
			oldView.follower(t, ctx, -1, 0, 77)
			second, view := connectObserver(t, ctx, opts)
			secondID := receive(t, ctx, ready)
			view.follower(t, ctx, -1, 0, 77)
			if v := receive(t, ctx, oldView.views); !v.removed {
				t.Fatalf("old view persisted: %+v", v)
			}
			check(t, client.SendWalkOrdered(first, followerID, 1))
			first.Disconnect()
			if receive(t, ctx, left) != firstID {
				t.Fatal("old connection unexpectedly replaced")
			}
			check(t, client.SendWalkOrdered(second, followerID, 1))
			if receive(t, ctx, commands) != secondID {
				t.Fatal("old grant survived")
			}
			view.follower(t, ctx, -1, 1, 77)
			landed := make(chan error, 1)
			onWorker(t, ctx, ws[0], func() {
				err := ws[0].TeleportOnTick(followerID, golem.TeleportTarget{Position: p.Vec3{X: 70}}, func(dst *golem.Worker, e golem.Entity, err error) {
					if dst != ws[2] || e == nil {
						t.Error("wrong arrival")
					}
					landed <- err
				})
				if err != nil {
					landed <- err
				}
			})
			check(t, receive(t, ctx, landed))
			view.follower(t, ctx, 70, 1, 77)
			second.Disconnect()
			if receive(t, ctx, left) != secondID {
				t.Fatal("lost disconnect")
			}
			_, again := connectObserver(t, ctx, opts)
			receive(t, ctx, ready)
			again.follower(t, ctx, 70, 1, 77)
		})
	}
}

// Both login results were authorized against the same previous session.
// Only the first to reach the authoritative tick can replace it.
func TestCompetingLogins(t *testing.T) {
	for _, kind := range []c.TransportKind{c.TransportWebSocket, c.TransportWebTransport} {
		t.Run(string(kind), func(t *testing.T) {
			s, opts, _ := splitTransport(t, kind)
			ws := s.Workers()
			type login struct {
				w  *golem.Worker
				id int64
			}
			connected := make(chan login, 3)
			for _, w := range ws {
				game.NewWorkerRuntime(w)
				w.OnConnect(func(sess *golem.Session) { connected <- login{w, sess.ID} })
			}
			check(t, ws[0].CreateEntity(game.NewSyncedWalker(-1, 0, 0, 77, followerID)))
			ctx := startGame(t, s)
			for _, hash := range s.WebTransportCertificateHashes() {
				opts.ServerCertificateHashes = append(opts.ServerCertificateHashes, c.CertificateHash(hash))
			}
			connectObserver(t, ctx, opts)
			first := receive(t, ctx, connected)
			view := golem.AvatarOptions{FOIRadius: 8}
			onWorker(t, ctx, first.w, func() {
				if err := first.w.BindAvatar(first.id, followerID, view); err != nil {
					t.Error(err)
				}
			})
			var contenders []login
			for range 2 {
				connectObserver(t, ctx, opts)
				contenders = append(contenders, receive(t, ctx, connected))
			}
			type result struct {
				id  int64
				err error
			}
			answers := make(chan result, 2)
			for _, candidate := range contenders {
				check(t, candidate.w.Post(func(*golem.Server) {
					err := candidate.w.MoveSessionToEntity(candidate.id, followerID, func(dst *golem.Worker, sess *golem.Session, err error) {
						if err != nil {
							t.Error(err)
						} else {
							err = dst.TakeOverAvatar(first.id, sess.ID, followerID, view)
						}
						answers <- result{sess.ID, err}
					})
					if err != nil {
						t.Error(err)
						answers <- result{candidate.id, err}
					}
				}))
			}
			won, lost := receive(t, ctx, answers), receive(t, ctx, answers)
			if won.err != nil || lost.err == nil {
				t.Fatal(won, lost)
			}
			onWorker(t, ctx, ws[0], func() {
				owner, _ := ws[0].Owner(followerID)
				_, old := ws[0].Avatar(first.id)
				_, other := ws[0].Avatar(lost.id)
				if owner != won.id || old || other || s.SessionCount() != 3 {
					t.Error("wrong control or session closed")
				}
			})
		})
	}
}
