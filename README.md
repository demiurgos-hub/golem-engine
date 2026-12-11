![Golem Engine](.github/images/golem-logo-small.png)

Golem Engine lets you build server-authoritative multiplayer backends in Go, and generate type-safe clients for multiple languages and engines from one shared protocol. It's a full tick-based engine with physics, navigation, and interest management, designed to support worlds with high player and entity density.

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go Reference](https://pkg.go.dev/badge/github.com/demiurgos-hub/golem-engine.svg)](https://pkg.go.dev/github.com/demiurgos-hub/golem-engine)
[![Go Version](https://img.shields.io/badge/go-1.26%2B-00ADD8.svg)](go.mod)
[![npm](https://img.shields.io/npm/v/golem-engine.svg)](https://www.npmjs.com/package/golem-engine)
[![Release](https://img.shields.io/badge/release-v0.4.0-orange.svg)](CHANGELOG.md)

[Website](https://golemengine.dev/) · [Documentation](https://golemengine.dev/docs/) · [Changelog](CHANGELOG.md)

## Features

- **Authoritative by default.** The server runs the simulation and owns state; per-session ownership lets a client drive its own entity.
- **Schema-driven codegen.** Define entities, commands, and events in YAML; generate server scaffolding, `entities.proto`, and typed clients with zero boilerplate.
- **Multi-stack clients.** One protocol shared across Go (Ebiten), JavaScript/TypeScript (Phaser and Svelte/Threlte), and C# (Unity).
- **Built for density.** A fixed tick loop and compact binary deltas keep hundreds of players and thousands of entities in sync.
- **Interest management.** Field-of-interest sends each player only what they are meant to see.
- **Physics & navigation.** Both sit behind interfaces with swappable backends, so you can trade speed for depth as your game grows.
- **Batteries included.** World snapshots, map/tile serving for 2D games, and other helpers that cut plumbing.
- **Modern networking.** WebSocket and WebTransport (HTTP/3) with reliable/ordered datagram delivery modes over UDP.

## Repository layout

| Path | Role |
| --- | --- |
| `cmd/golem-bake/` | Codegen CLI: runs `golem-bake` from a consumer project root. |
| `schema/` | `golem.yaml` plus entity, command, event, and world YAML loading and template data. |
| `codegen/` | `Bake`, embedded templates, and integration targets (`go-server`, `go-client`, `js-client`, `phaser`, `threlte`, `ebiten`, `csharp-client`, `unity`). |
| `golem/` | Runtime loop: `Server`, tick/delta hooks, world data, and networking. |
| `golem/registry/` | Thread-safe entity registry and the `Entity` interface. |
| `golem/world/` | Thread-safe store for static world data. |
| `golem/collision/`, `golem/nav/` | Physics and navigation, with swappable backends (nested Go modules). |
| `golem-go-client/` | Native Go client runtime. |
| `golem-ebiten/` | Ebiten client lifecycle and generated bridge helpers. |
| `golem-js/` | JS/TS runtime, published to npm as `golem-engine`. |
| `golem-phaser/` | Phaser 4 helper package built on `golem-engine`. |
| `golem-threlte/` | Svelte 5/Threlte 8 reactive bindings and entity components. |
| `examples/threlte/` | Runnable Threlte frontend and Go server, with generated protocol and bridge. |
| `golem-unity/` | Unity client package. |

> **Note:** `golem/collision/` and `golem/nav/` (and their backends) are nested Go modules resolved by a local `go.work` during development. Consumers building outside a workspace need published versions of these modules.

## Quick start

### Install the CLI

```bash
go install github.com/demiurgos-hub/golem-engine/cmd/golem-bake@latest
```

### Describe your project

Add a `golem.yaml` at your project root:

```yaml
entity_schema: schemas/entities/
command_schema: schemas/commands/
world_schema: schemas/world/
event_schema: schemas/events/
types_schema: schemas/types/

simulation:
  dimensions: 2

proto:
  package: game
  go_package: example.com/game/pb
  out: gen/pb

integrations:
  go-server:
    out: gen/server
    package: server
  js-client:
    out: web/src/gen
```

Define an entity (for example `schemas/entities/player.yaml`):

```yaml
entity: Player
vars:
  health: { type: int32, tag: 1 }
  inventory: { type: list<Item>, tag: 2 }
  equipment: { type: dict<string, Item>, tag: 3 }
```

Entity, command, and event schemas may set an optional root `tag` to pin their
field in the generated `EntityUpdate`, `ClientMessage`, or `ServerEvent` oneof.
Declarations without it keep their legacy sequential assignment; use an
explicit tag when adding a schema without renumbering an already shipped wire
contract. Entity tags reserve a consecutive state/delta pair, and all explicit
tags must be legal, non-overlapping protobuf field numbers.

### Generate

Run the CLI from your project root:

```bash
golem-bake
```

This emits the `entities.proto` reference, server scaffolding, and typed clients for every integration you enabled. See [Minimal server wiring](https://golemengine.dev/docs/) for how to stand up the `Server` and tick loop.

To verify in CI or a `docker build` that committed generated code matches the schemas, run:

```bash
golem-bake --check
```

It renders into a temporary directory with the same toolchain (`gofmt`, and TypeScript for `js-client`) and never writes to the project. Exit code 0 means up to date; 1 lists each `missing`, `stale` or `unexpected` (retired generated file still carrying the Golem header) path; 2 means a usage or configuration error. CRLF and LF line endings compare equal. `golem-bake -h` shows all modes.

### Deploying

Two calls adopt every deploy setting; with no `GOLEM_*` variables set the server runs exactly as before:

```go
srv, rt := synced.NewServer(golem.ServerConfigFromEnv(golem.ServerConfig{TickRate: 20}))
err := rt.Host(ctx, synced.HostOptions{HTTPAddr: "127.0.0.1:8080", API: api, AssetsDir: "web/dist", AfterRestore: seed})
```

- `GOLEM_ADDR`, `GOLEM_TICK_RATE`, `GOLEM_WT_ALLOWED_ORIGINS`: realtime listen address, tick rate, allowed WebTransport origins.
- `GOLEM_TLS_CERT_FILE`, `GOLEM_TLS_KEY_FILE`, `GOLEM_TLS_RELOAD_INTERVAL`: certificate pair for WebTransport and the sidecar, and its reload poll.
- `GOLEM_HTTP_ADDR`: sidecar serving `/api/realtime-config`, the WebSocket endpoint `/api/ws`, the game API and assets.
- `GOLEM_PUBLIC_URL`, `GOLEM_WS_FALLBACK_URL`, `GOLEM_TLS_PINNED`: what the realtime config advertises to clients.
- `GOLEM_ADMIN_ADDR`, `GOLEM_ADMIN_TOKEN`: operator admin listener (`/live`, `/ready`, `/info`, `/stats`, `POST /snapshot`, `POST /reload-tls`).
- Set `GOLEM_SNAPSHOT_DIR` and optionally `GOLEM_SNAPSHOT_INTERVAL` to keep `world.snapshot` across restarts.
- Set `GOLEM_INSPECTOR_HUB_URL`, `GOLEM_INSPECTOR_TOKEN`, `GOLEM_INSPECTOR_TARGET_ID` and `GOLEM_INSPECTOR_LABELS` to attach and identify the Inspector agent.
- `GOLEM_INSPECTOR_RATE_HZ` caps the number of coalesced Inspector updates per second while viewed. It accepts finite positive numbers and defaults to 10. Malformed Inspector values are logged by variable name and ignored.

Call `host.LocalDevelopment` before constructing the server to enable loopback WebTransport and advertise the sidecar's WebSocket fallback.

```go
cfg, opts := host.LocalDevelopment(
    golem.ServerConfig{Addr: "127.0.0.1:8080"},
    synced.HostOptions{HTTPAddr: "127.0.0.1:8080", AssetsDir: "web/dist"},
)
_, rt := synced.NewServer(cfg)
err := rt.Host(ctx, opts)
```

This fills missing realtime URLs for loopback listen addresses without TLS files. The in-memory WebTransport certificate is generated on loopback, and its hash is published for pinning by default. The WebSocket sidecar uses plain HTTP for local development. Deploy variables override these defaults, including the addresses, URLs and pinning. A WebTransport listener on a non-loopback address requires TLS files.

Read the negotiated transport from `client.connectedTransport` in TypeScript, `client.ConnectedTransport()` in Go, or `session.TransportKind()` from a Go server session. The TypeScript client returns `undefined` until a connection opens and after it closes. Its connected state and the Phaser and Threlte connection status also expose the selected `transport`.

## Client packages

| Stack | Package | Install |
| --- | --- | --- |
| JavaScript / TypeScript | `golem-engine` | `npm install golem-engine` |
| Phaser 4 | `golem-phaser` | `npm install golem-phaser` |
| Svelte / Threlte | `golem-threlte` | `npm install golem-threlte` |
| Go / Ebiten | `golem-ebiten` | `go get github.com/demiurgos-hub/golem-engine/golem-ebiten` |
| Unity (C#) | `io.demiurgos.golemengine` | Unity Package Manager git URL `https://github.com/demiurgos-hub/golem-engine.git?path=/golem-unity#v0.4.0` |

Generated client classes import these runtimes and share one binary protocol with the server.

## Documentation

Full documentation lives at **[golemengine.dev/docs](https://golemengine.dev/docs/)**, including:

- **Configuration & schema** — `golem.yaml`, entity/command/world/event schemas, custom types & collections.
- **Server & simulation** — game loop, creation/destruction, authority, interest management, snapshots, profiling.
- **Physics** — backends & wiring, colliders, contacts & events, overlap/cast queries, 3D collision.
- **Navigation** — backends & wiring, map sources, `NavAgent`.
- **Clients & networking** — channels & transports, state updates, client commands, and per-stack integration guides.

## Building & testing

```bash
# Root Go module
go test ./...

# JS runtime
cd golem-js && npm test

# Phaser package
cd golem-phaser && npm test

# Svelte/Threlte integration (build golem-js first)
cd golem-threlte && npm test
```

The nested modules under `golem/collision/` and `golem/nav/` are developed with a local `go.work`. Do not commit `go.work` or `go.work.sum`. The npm package `dist/` directories are generated by `npm run build` and `npm prepack`; do not hand-edit or commit them.

## Status

Golem Engine is at **v0.4.0**. Public APIs and generated output may still change between releases; see [`CHANGELOG.md`](CHANGELOG.md) for details.

## Contributing

Contributions are welcome. Please keep changes scoped to the subsystem you are editing and follow the existing local patterns before introducing new abstractions. Run the relevant tests above before opening a pull request.

## License

Licensed under the [Apache License 2.0](LICENSE).

---

**Golem Engine** is developed and maintained by Demiurgos B.V.

[Website](https://demiurgos.io) · [contact@demiurgos.io](mailto:contact@demiurgos.io)
