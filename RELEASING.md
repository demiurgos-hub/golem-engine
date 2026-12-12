# Releasing Golem Engine

A release publishes the Go modules, the npm packages, the Unity package, the Inspector image and the release page. Work on `develop`; `main` follows the root tag.

## Coordinate dependencies

Develop and validate Golem Engine, navmesh-go and box3d-go on `develop`. During development pin pushed commits with Go pseudo-versions where necessary. Keep machine-specific paths in ignored workspaces.

For the next release, promote any required Box3D changes to its `main` and publish its revision first. Then promote navmesh-go to `main` and publish it. Replace development pins throughout Golem Engine with the published versions, including nested modules. Resolve modules with `GOWORK=off` and qualify the standalone builds before promoting Golem Engine under the procedure below. Synchronize all three development branches with their released changes afterwards.

Upgrade readers before switching exporters to navigation geometry kind 4. Existing b–c terrain sidecars remain readable. Consumers inspecting `NavigationAssets` must handle compact heightfields. Rebuild physics preparation caches for version 5 and invalidate downstream navigation caches keyed outside the engine.

## 1. Check

Run every check listed in [`AGENTS.md`](AGENTS.md): the root and nested Go modules, the examples, golem-js, golem-phaser, golem-threlte, the Inspector UI and the threlte example. Navigation and physics qualification follow [`qualification/RELEASE.md`](qualification/RELEASE.md).

## 2. Prepare

In one `release: prepare vX.Y.Z` commit:

- Rename `## Unreleased` in `CHANGELOG.md` to `## [X.Y.Z] - YYYY-MM-DD`.
- Set `version` in `golem-js`, `golem-phaser` and `golem-threlte`, the adapters' `golem-engine` peer range and their lockfiles.
- Set `version` in `golem-unity/package.json`, and its `io.demiurgos.webtransport` dependency to the released WebTransport package.
- Update version mentions in `README.md`.

## 3. Tag the Go modules

Tag in dependency order, so every module requires versions that already exist: modules without internal dependencies first (`golem/geometry`, `golem/collision`, `golem/nav`, and navmesh-go in its own repository), then their dependents, and the root module last. For each module:

1. Require the already published versions: `GOWORK=off go get <module>@<version>`, then `go mod tidy`.
2. Run `go vet ./...` and `go test ./...` with `GOWORK=off`.
3. Commit, tag `<module path>/vX.Y.Z` (the root module uses `vX.Y.Z`), push the commit and the tag.
4. Confirm that `https://proxy.golang.org/<module>/@v/vX.Y.Z.info` serves it.

Never ask the public proxy for a version before its tag is pushed: it caches "unknown revision" for about an hour. A version the proxy has served is recorded in the checksum database for good, so a pushed tag must never move. Release a fix under a new version or, for the Unity package, a new `upm/` tag.

Pushing the root tag `vX.Y.Z` publishes the Inspector image through `.github/workflows/inspector-image.yml`; check that the run succeeds.

## 4. Tag the Unity package

Unity installs the package from the `upm` branch, which holds only the contents of `golem-unity/`. Add one commit for the release and tag it `upm/vX.Y.Z`:

```sh
tree=$(git rev-parse vX.Y.Z:golem-unity)
commit=$(git commit-tree "$tree" -p refs/heads/upm -m "io.demiurgos.golemengine X.Y.Z")
git update-ref refs/heads/upm "$commit"
git tag -a upm/vX.Y.Z -m "io.demiurgos.golemengine X.Y.Z (Unity package)" "$commit"
git push origin refs/heads/upm refs/tags/upm/vX.Y.Z
```

Verify it in a new Unity project whose `Packages/manifest.json` lists only the two published git URLs, `https://github.com/demiurgos-hub/webtransport-csharp.git#upm/vA.B.C` and `https://github.com/demiurgos-hub/golem-engine.git#upm/vX.Y.Z`: Unity must resolve both and compile without errors.

## 5. Publish

1. Point `examples/` and the `qualification/` version maps at the published versions; commit.
2. Fast-forward `main` to the release and push `main` and `develop`.
3. Publish npm from `golem-js` first, then `golem-phaser` and `golem-threlte` (`npm publish`, which needs two-factor confirmation).
4. Create the GitHub release for `vX.Y.Z` with the highlights and links to the changelog.
5. Update the install versions in the website documentation and deploy it.
