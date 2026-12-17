![Golem Engine](.github/images/golem-logo-small.png)

**Golem Engine is a Go engine for authoritative multiplayer game servers, from four-player matches to persistent MMO worlds with tens of thousands of entities and hundreds of concurrent players.** Describe your game's entities once and Golem runs the world on the server, in 2D or full 3D, with physics, navigation and many worlds in one process. It generates typed clients for the browser, Unity and Go from the same schema.

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go Reference](https://pkg.go.dev/badge/github.com/demiurgos-hub/golem-engine.svg)](https://pkg.go.dev/github.com/demiurgos-hub/golem-engine)
[![Go Version](https://img.shields.io/badge/go-1.26%2B-00ADD8.svg)](go.mod)
[![npm](https://img.shields.io/npm/v/golem-engine.svg)](https://www.npmjs.com/package/golem-engine)
[![Release](https://img.shields.io/github/v/release/demiurgos-hub/golem-engine?color=orange)](https://github.com/demiurgos-hub/golem-engine/releases/latest)

[Website](https://golemengine.dev/) · [Documentation](https://golemengine.dev/docs/) · [Discord](https://discord.gg/pYJ8TDaXSY) · [Discussions](https://github.com/demiurgos-hub/golem-engine/discussions) · [Latest release](https://github.com/demiurgos-hub/golem-engine/releases/latest) · [Changelog](CHANGELOG.md)

## Why Golem

- **One schema, every client.** Define entities, commands and events in YAML. `golem-bake` generates the server scaffolding and typed clients for TypeScript, Unity (C#) and Go, all speaking one compact binary protocol.
- **The browser is a full platform.** Next to Unity and native Go clients, players can join straight from a browser tab with no download or plugin. Bindings for Phaser and Svelte/Threlte put server entities on screen in 2D or 3D, and the server can host your web build and its assets too.
- **Built for MMOs.** One authoritative server keeps a shared, persistent world in sync for all its players. Interest management sends each player only the part of the world around them, and entities that aren't changing cost almost nothing.
- **2D or full 3D, on the server.** Server-authoritative 3D physics in pure Go: rigid bodies, joints, sensors, continuous collision and character controllers that handle stairs, slopes and moving platforms. 3D navigation meshes rebuild in the background while the world changes. 2D games get grid pathfinding and lightweight collision backends.
- **Author in Unity.** Golem Scribe exports entity schemas, colliders, terrain, navigation geometry and placeable Object Templates straight from your scenes and prefabs.
- **Spaces: many worlds, one server.** Host caves, dungeons, interiors or match instances side by side. Each has its own physics, navigation and world data, and entities move freely between them.
- **Modern networking.** WebTransport (HTTP/3) for every client, with reliable and unreliable datagram lanes and an automatic WebSocket fallback.
- **Ready for production.** Durable world snapshots, a deploy contract configured from `GOLEM_*` environment variables, an admin endpoint with health, stats and profiling, and the [Golem Inspector](https://golemengine.dev/docs/server/inspector/) for watching live worlds. [Golem Deploy](https://github.com/demiurgos-hub/golem-deploy) uses the same deploy contract to self-host your games.

## How it works

**1. Describe your game.** A `golem.yaml` at your project root names your schemas and the clients to generate:

```yaml
entity_schema: schemas/entities/
command_schema: schemas/commands/

simulation:
  dimensions: 3

proto:
  package: game
  out: schemas/game.proto

integrations:
  go-server:
    out: server/synced
    package: synced
  js-client:
    out: web/src/gen
```

Each entity lists its replicated variables (`schemas/entities/player.yaml`):

```yaml
entity: Player
vars:
  name: { type: string, tag: 1 }
  health: { type: int32, tag: 2 }
```

**2. Generate.** Install the CLI once, then run it from your project root:

```bash
go install github.com/demiurgos-hub/golem-engine/cmd/golem-bake@v0.4.1
golem-bake
```

**3. Run the server.** The generated package wires the protocol into a `golem.Server`; you add the gameplay:

```go
srv, rt := synced.NewServer(golem.ServerConfig{TickRate: 20, Addr: ":8080"})

srv.OnConnect(func(sess *golem.Session) {
	// Spawn the player's entity.
})
srv.OnTick(func(dt float64, s *golem.Server) {
	// World rules: spawn waves, match timers.
})

if err := srv.Run(ctx); err != nil && err != context.Canceled {
	log.Fatal(err)
}
```

Clients connect with the generated code and receive state updates after every tick; `rt` holds the generated command handlers and event senders. Continue with [Minimal server wiring](https://golemengine.dev/docs/getting-started/minimal-server/) and [Your first entity](https://golemengine.dev/docs/getting-started/entities/).

## Packages

| Use | Package | Install |
| --- | --- | --- |
| Server runtime | `github.com/demiurgos-hub/golem-engine` | `go get github.com/demiurgos-hub/golem-engine@v0.4.1` |
| Browser (TypeScript) | `golem-engine` | `npm install golem-engine` |
| Phaser 4 | `golem-phaser` | `npm install golem-phaser` |
| Svelte / Threlte | `golem-threlte` | `npm install golem-threlte` |
| Go / Ebiten | `golem-go-client`, `golem-ebiten` | `go get github.com/demiurgos-hub/golem-engine/golem-ebiten@v0.4.1` |
| Unity (C#) | `io.demiurgos.golemengine` | Package Manager git URL `https://github.com/demiurgos-hub/golem-engine.git#upm/v0.4.1`, together with its WebTransport dependency `https://github.com/demiurgos-hub/webtransport-csharp.git#upm/v0.3.1` |

WebTransport in Unity currently requires Windows x64. See the [Unity client guide](https://golemengine.dev/docs/clients/unity-client/) for setup.

3D physics, 3D navigation, Object Templates and the 2D backends are separate Go modules you add when you need them. See [Installation](https://golemengine.dev/docs/getting-started/installation/) for their versions.

## Learn more

- **[Documentation](https://golemengine.dev/docs/)**: schemas, the game loop, interest management, [spaces](https://golemengine.dev/docs/server/spaces/), [3D physics](https://golemengine.dev/docs/physics/physics3d/), [surface navigation](https://golemengine.dev/docs/navigation/surface-navigation/), networking, every client stack and [deployment](https://golemengine.dev/docs/deploy/game-integration/).
- **[Sample games](https://golemengine.dev/docs/getting-started/sample-games/)** — play [Sluice Vault](https://github.com/demiurgos-hub/golem-sample-phaser) (Phaser), [Sky Foundry](https://github.com/demiurgos-hub/golem-sample-threlte) (Threlte), [Cloud Roost](https://github.com/demiurgos-hub/golem-sample-unity) (Unity) or [Orbit Yard](https://github.com/demiurgos-hub/golem-sample-ebiten) (Ebiten). To load-test a server with bots and a browser, try [The Wild Frontier](https://github.com/demiurgos-hub/golem-sample-scale).
- **[Golem Deploy](https://github.com/demiurgos-hub/golem-deploy)**: self-host Golem games on your own Linux server. It builds your repository into an image and runs the game with TLS certificates, saved-world backups and the Inspector, all from a web panel. Early development.
- **[navmesh-go](https://github.com/demiurgos-hub/navmesh-go)**: the pure-Go navigation mesh library behind 3D navigation.
- **[box3d-go](https://github.com/demiurgos-hub/box3d-go)**: the pure-Go physics engine behind 3D physics, built for server simulation: continuous collision for fast bodies, sensors that work without stepping, precise casts and queries, mesh cooking and multi-core solving. It grew out of [gataengine/box3d-go](https://github.com/gataengine/box3d-go), a port of Erin Catto's [Box3D](https://github.com/erincatto/box3d).
- **[`examples/`](examples/)**: a Svelte/Threlte game with its Go server, a navigation server that survives restarts, and physics and Unity integration workloads.

## Repository layout

| Path | Contents |
| --- | --- |
| `golem/` | Server runtime: tick loop, entities, replication, networking, spaces, snapshots, hosting. |
| `golem/physics3d/`, `golem/nav/`, `golem/collision/`, `golem/objecttemplate/` | Physics, navigation and collision contracts and backends (separate Go modules). |
| `golem/inspector/`, `cmd/golem-inspector/`, `golem-inspector/` | The Inspector agent, hub and web UI. |
| `cmd/golem-bake/`, `schema/`, `codegen/` | The code generator. |
| `golem-js/`, `golem-phaser/`, `golem-threlte/` | Browser runtime and renderer bindings (npm). |
| `golem-go-client/`, `golem-ebiten/` | Native Go client runtime and Ebiten helpers. |
| `golem-unity/` | Unity client package and Golem Scribe. |
| `examples/`, `qualification/` | Example games and workloads, and performance qualification tooling. |

## Development

Run `go test ./...` from the repository root for the main module, and `npm test` in `golem-js/`, `golem-phaser/` and `golem-threlte/` (build `golem-js` first). The nested Go modules and examples are tested on their own; [`AGENTS.md`](AGENTS.md) lists every check. Don't commit `go.work` files or the npm `dist/` directories.

## Community and contributions

Join the [Discord server](https://discord.gg/pYJ8TDaXSY) to chat with other developers, get help and share what you're building.

Use [GitHub Discussions](https://github.com/demiurgos-hub/golem-engine/discussions) for technical questions, feature ideas and longer conversations.

Found a bug? [Open an issue](https://github.com/demiurgos-hub/golem-engine/issues).

We aren't accepting external pull requests yet. See [Contributing](CONTRIBUTING.md) for other ways to help.

## Status

Golem Engine is pre-1.0: public APIs and generated output can still change between releases. Each release lists its changes and migration notes in the [changelog](CHANGELOG.md).

## License

Licensed under the [Apache License 2.0](LICENSE).

---

**Golem Engine** is developed and maintained by Demiurgos B.V.

[Website](https://demiurgos.io) · [contact@demiurgos.io](mailto:contact@demiurgos.io)
