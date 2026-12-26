# AGENTS.md

## Project Overview

Golem Engine is a Go module for building multiplayer game backends. It includes a small runtime (`golem`) with a tick-based game loop, entity registry, serialized per-tick deltas, static world data, and a code generator (`golem-bake`) that reads `golem.yaml`, entity YAML, and world YAML to emit protobuf and integration code from templates under `codegen/templates/`.

## Layout

| Path | Role |
| --- | --- |
| `cmd/golem-bake/` | CLI entrypoint: `golem-bake` runs codegen from a consumer project root. |
| `cmd/golem-inspector/` | Golem Inspector hub binary; embeds the UI built from `golem-inspector/` into `web/dist`. |
| `schema/` | `golem.yaml` plus entity, command, and world YAML loading and template data. |
| `codegen/` | `Bake`, embedded templates, and integration targets such as `go-server`, `go-client`, and `js-client`. |
| `golem/` | Runtime loop: `Server`, tick/delta hooks, world data, networking entrypoints, and re-exports for generated code. |
| `golem/registry/` | Thread-safe entity registry and `Entity` interface. |
| `golem/content/` | Immutable portable gameplay definitions, typed references, validation and content identity, independent of replication. |
| `golem/geometry/` | Independent bounded binary mesh/heightfield source codec shared by physics and navigation loaders. |
| `golem/world/` | Thread-safe store for static world data. |
| `golem/visibility/` | Named visibility group policy manager (non-thread-safe; `Server` provides concurrency). |
| `golem/objecttemplate/` | Separate module loading root-local Object Template catalogs and placing copies into physics3d, `collision.Backend` and navigation. |
| `golem/nav/surface/` | Backend-independent 3D surface, route, snapshot, and query contracts in the shared nav module. |
| `golem/nav/agent/` | Stepped path follower on the surface contracts, in the shared nav module: the game steps it and writes positions itself. |
| `golem/nav/navmesh/` | Separate module adapting navmesh-go; `navmesh.World` hosts a changing mesh; explicit geometry source parser and `golem-nav-bake` CLI. |
| `golem/navigation*.go` | Server-owned navigation scheduling, movement/motor/traversal policy, lifecycle and checkpoint intents. |
| `examples/navigation-stress/` | Separate module exercising the actual server against seeded worlds, churn and checkpoint/restart. |
| `examples/physics-stress/` | Separate actual-server physics/navigation workload with fixed full counts, explicit reduced diagnostics and validation-workspace evidence. |
| `examples/unity-integration/` | Small generated Go consumer for live Unity definition presentation, physical navigation and paired restart; fixture sources and runner live under `qualification/`. |
| `qualification/` | Isolated candidate archives and workload/platform qualification tooling; generated evidence belongs in the validation workspace. |
| `golem/auth/` | Token-in-query-param `OnUpgrade` handshake helper (not an account/JWT framework). |
| `golem/inspector/` | In-process inspector agent streaming full entity state to a hub; `wire/` holds the protocol, schema descriptor and generic state merge; `hub/` is the embeddable hub library. |
| `golem-inspector/` | React/Vite inspector UI (private npm package), schema-driven and game-agnostic. |
| `examples/inspector-demo/` | Separate module: generated headless world with the inspector agent attached from environment variables. |
| `golem-go-client/` | Native Go client runtime. |
| `golem-ebiten/` | Ebiten client lifecycle and generated bridge helpers. |
| `golem-js/` | JS/TS runtime npm package (`golem-engine`). |
| `golem-phaser/` | Phaser helper package built on `golem-engine`. |
| `golem-threlte/` | Svelte context/reactive bindings and Threlte entity presentation built on `golem-engine`. |
| `examples/threlte/` | Co-versioned runnable Svelte/Threlte game and minimal Go server (nested module). |
| `golem-unity/` | Unity client package (runtime, WebTransport transport, Scribe editor, realtime bootstrap). |

## Subsystem Boundaries

- Tooling is `cmd/`, `schema/`, and `codegen/`. Runtime library code is `golem/`, `golem/registry/`, `golem/world/`, `golem/visibility/`, and `golem/auth/`.
- `golem/registry`, `golem/world`, `golem/visibility`, and `golem/auth` do not import `golem`. Prefer depending on `golem/registry` for storage/entity-only work, `golem/world` for world-data-only work, `golem/visibility` for group-policy-only work, and `golem/auth` for token-query `OnUpgrade` helpers.
- `golem/objecttemplate` owns template catalogs and placement without importing the root runtime or registry; test its nested module explicitly with `GOWORK=off`.
- `golem/content` owns portable definition validation and immutable catalogs without importing the root runtime, Unity or physics/navigation backends. Content schemas and hashes are separate from entity/world schemas and wire fingerprints.
- `golem/inspector/wire` and `golem/inspector/hub` do not import `golem`; only the agent in `golem/inspector` does. The inspector is read-only and entity-only.
- `golem/geometry` owns compact source bytes, contained sidecar resolution and lossless heightfield expansion. It has no runtime or backend dependency; test its nested module explicitly.
- Consumer repos hold `golem.yaml` and schema YAML at their root. This engine repo may omit them.

## Shared Cursor and Codex Rules

`.cursor/rules/*.mdc` is the shared source of detailed repository rules for both Cursor and Codex.

- When a subsystem's layout or responsibilities change, update the matching rule's description, boundaries, and globs. This includes cross-cutting rules such as `.cursor/rules/bake-pipeline.mdc`, not only `subsystem-*.mdc` files.

### Codex-only discovery bridge

The instructions in this subsection are for Codex only. Cursor already loads `.cursor/rules` natively and must not manually enumerate or reload `.mdc` files in response to this subsection.

- When running in Codex, at the start of each task enumerate every `.cursor/rules/*.mdc` file from the filesystem and inspect its YAML front matter. Include ignored or untracked `*.local.mdc` files; do not limit discovery to files returned by Git or to `subsystem-*.mdc`.
- Read and follow the full body of every rule with `alwaysApply: true`.
- Read and follow the full body of any other rule when its `description` is relevant to the task or its `globs` match a file in the task scope.
- Re-evaluate applicable rules when the task scope changes or new files enter the scope.
- Treat an applicable `.mdc` rule as repository instruction. If it conflicts with this `AGENTS.md`, this file takes precedence.

## Git workflow

- Use `develop` as the development base for Golem Engine, navmesh-go and box3d-go. Reserve `main` for releases.
- Before starting a substantial feature or refactor, create `feature/<descriptive-name>` from the repository's `develop` branch. If the current branch already covers the task, stay on it.
- Commit automatically without asking for confirmation. Commit each logical phase as soon as its checks pass, before starting the next phase. Do not defer all commits until the end of a large implementation. For a small change, one commit after validation is sufficient.
- Keep each commit focused, independently understandable and buildable. Review the staged diff and include only changes for the task. Never commit unrelated user changes.
- On successful completion, push the working branch and verify that the remote branch points to the local commit. Report the branch and commits in the final response.
- Never merge, force-push or open a pull request unless explicitly requested.

## Build and Test

- Run tests and benchmarks on Linux. Record the execution environment with the results, including whether Linux ran under WSL2. For comparisons with Frontier's capacity benchmark, use separate native Linux machines for the server and load generator and match the original workload.
- Go root module: run `go test ./...` from the repo root for changes in the main module.
- Nested Go modules under `golem/collision/` and `golem/nav/` are developed with a local `go.work`. Do not commit `go.work` or `go.work.sum`.
- Test `golem/nav/navmesh` and `examples/navigation-server` explicitly; root `./...` excludes them. Standalone release checks use `GOWORK=off` and published dependency versions. External temporary modfiles may qualify unpublished local source, but are not evidence that release dependencies resolve.
- Test `examples/navigation-stress` separately. Navigation qualification builds, execution, generated worlds, temporary files and caches belong under `C:/Demiurgos/navmesh-validation/world-test`; preserve completed run directories. Timing workloads must not overlap fuzzing or unrelated benchmarks. Report cadence and missing measurements alongside latency.
- Test `examples/unity-integration` separately. Its live Unity runner reuses the existing content-validation project, stages exact package/generated sources, and preserves each run under `D:/Demiurgos/tests/physics-validation`. This bounded integration is not performance or published-dependency qualification.
- JS runtime: run `npm test` in `golem-js/`.
- Inspector UI: run `npm test`, `npm run typecheck` and `npm run build` in `golem-inspector/` (the build writes `cmd/golem-inspector/web/dist`). After changing `inspector.proto`, run `go test ./golem/inspector/wire -update` and rerun the UI tests against the new fixtures.
- Test `examples/inspector-demo` separately with a temporary modfile replacing the engine with local source; it verifies the baked inspector schema against baked encoders.
- Phaser package: run `npm test` in `golem-phaser/`.
- Threlte package: build `golem-js/` first, then run `npm test` in `golem-threlte/`; browser tests use Playwright Chromium. Run the example's `npm run check` and `npm run build` from `examples/threlte/`.
- npm package `dist/` directories are generated by `npm run build` and `npm prepack`; do not hand-edit or commit them.
- Pin pushed dependency revisions for standalone builds and keep local workspaces out of version control.
- Releases follow `RELEASING.md`: Go modules are tagged in dependency order, and the Unity package is published as a `upm/vX.Y.Z` tag on the `upm` branch.

## Code Style

- When adding a new exported Go function or method, add a brief godoc comment (`// Name ...`) describing what it does.
- When editing an existing exported Go function or method, update its comment if behavior, side effects, or caller expectations change.
- Inside functions, comment sparingly. Prefer comments that explain invariants, workarounds, API quirks, or performance tradeoffs over comments that restate the next line.
- Keep changes scoped to the subsystem being edited and follow existing local patterns before introducing new abstractions.

## Documentation

- User-facing docs live in the separate Astro Starlight website repo under its `docs/` directory, not under this engine repo.
- When public behavior changes, mention whether the website docs need a matching update.
- Documentation must match current public behavior in `cmd/golem-bake`, `schema/`, `codegen/`, `golem/`, `golem/registry/`, `golem/visibility/`, `golem/objecttemplate/`, `golem/inspector/`, `cmd/golem-inspector`, and `golem/auth/`.
