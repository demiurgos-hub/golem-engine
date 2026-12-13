# Golem Inspector Workbench

Bring the [Workbench layout](../golem-inspector/mockups/workbench.html) to the [live Golem Inspector](../golem-inspector/src/App.tsx). Developers should be able to find and follow an entity in a world with 50 or more types while keeping the list, map and details in view.

**One space at a time across the entire Workbench.** Remove “All Spaces”, space multi-select and the separate map selector. One active space sets the scope for search, counts, the list, map, details, density and exports. The mockup remains a visual reference. The behavior below takes precedence.

## In scope

| Feature | What developers can do |
|---|---|
| Scalable filtering | Choose a space and filter by many types without adding a button for every type. |
| Unified search | Find a type or entity ID in one search field. |
| Starred entities | Mark entities for the session and show only starred matches in the active space. |
| Copy and export | Copy an entity and download filtered summaries or full state. |
| Keyboard shortcuts | Reach frequent actions from the keyboard and see available shortcuts in the UI. |
| Follow entity | Keep a moving entity centered, including when it changes spaces. |
| Density overlay | See where matching entities cluster in the active space. |
| Type Appearance | Choose a color and symbol for each type and reuse them across targets in the same project. |

The Inspector stays read-only and entity-only. Entity management, Pause, Motion Trail and Changes are out of scope.

## One active space

The current [filters](../golem-inspector/src/lib/filters.ts) let the list span several spaces while the [map](../golem-inspector/src/features/map/WorldMap.tsx) can choose its own space. Replace both choices with one single-select control in the Workbench toolbar.

- Discover available spaces from the target’s complete entity set, before applying search or filters. Start in the lowest numbered space. Hide the selector when only one space exists.
- Keep the active space when clearing filters or when a search has zero matches. A manual space change keeps the query, type filters and starred-only setting, ends Follow, clears the selection and fits the new map.
- During a resync, wait for the complete snapshot before changing spaces. If the active space genuinely disappears, prefer a valid Follow destination, otherwise select the lowest remaining space. If none remain, show an empty view.
- Reset space, filters and selection when switching targets. Keep target-wide connection statistics separate from counts for the active space.

## Search, filters and shortcuts

Use the mockup’s compact toolbar. The **Types** menu has a search field, counts, checkboxes, a view of selected types, Select matching and Clear. Keep the menu bounded and scrollable. Changing type selections should leave other options visible. Clearing type selections allows every type in the active space.

The **entity search** matches partial type names and IDs, ignoring case. Use `#1042` for an exact ID. Combine search, selected types and starred-only with the active space. The list, map and export use the same results. Panning the camera leaves those results unchanged.

Shortcuts are `/` for search, `T` for Types, `F` to center once, `Shift+F` to toggle Follow, `?` for help and `Esc` to dismiss the topmost panel. Keep visible controls, keyboard navigation and focus indicators. Avoid intercepting typing, text composition or browser shortcuts.

## Starred entities

**Stars last for one session.** Keep stars in memory for the active target. Filtering an entity out or moving it to another space keeps its star. Remove the star when the entity is removed. Clear all stars on a target change, disconnect or page reload.

During an ordinary resync, wait for the full snapshot before dropping missing entities. If the connection ends, a new entity with the same ID must start unstarred.

## Follow entity

**Follow changes the active space automatically.** Look up the followed ID in the target’s full live data before filtering by space. If it still matches the query, type and starred-only filters, switch the whole Workbench to its destination. Keep the entity selected and preserve zoom. Never broaden the filters.

| What happens to Wanderer #1042 | Expected result |
|---|---|
| It moves from Space 0 to Space 1 with Follow on. | The selector, list, map, details, density and export scope switch together to Space 1. Its star stays with it. |
| It moves with Follow off and Space 0 still has entities. | Stay in Space 0 and clear its selection. The star is visible again in Space 1. |
| The user filters it out while following. | Stop Follow, clear the hidden selection and explain why tracking stopped. |

The Follow control shows the entity’s type and ID while active. Zooming keeps Follow active. Manual panning, selecting another entity, removal and disconnection stop it.

## Density overlay

Draw a translucent layer beneath the markers using matching positions in the active space. For example, 30 players in Space 1 and 40 at the same coordinates in Space 2 should produce a count of 30 or 40 depending on the selected space. Clear the previous layer on every space change, including Follow.

## Type Appearance

**Save settings per project.** In the same browser and Inspector origin, two targets labeled `project=demo` share the color and symbol for `Wanderer`. A target without a project label gets its own settings by target ID. Stars, filters and selections stay separate.

Use the [target’s project label](../golem-inspector/src/api/targets.ts) from [GOLEM_INSPECTOR_LABELS](../golem/inspector/options.go). The browser storage key distinguishes projects from unlabeled targets and uses the exact type name within each profile. Unchanged names retain their settings across schema revisions. This requires no cookies or server storage.

Adapt the mockup’s searchable type list, palette, custom color, symbol picker and preview. Save applies the same markers to the map, list, filters and details. Cancel discards the draft. Reset restores the default for one type. If local storage is unavailable, keep changes in memory and tell the user they will expire.

## Copy and export

Offer **Copy ID** and **Copy JSON** for the selected entity. Export every match in the active space at the instant of the request, including rows outside the visible list and markers outside the camera. Show the space and match count before download.

| Mode | Contents | Format |
|---|---|---|
| Summary | ID, type, space, position and revision | CSV or JSON |
| Full state | Summary plus all decoded variables, including nested objects and collections | JSON |

## Implementation order

Keep the work in the React Inspector. The [entity store](../golem-inspector/src/store/entityStore.ts) receives all spaces and replaces records as updates arrive. Keep that subscription intact so Follow can detect moves. Filtering stays local. No changes to the Go runtime, hub or [wire format](../golem/inspector/wire/inspector.proto) are planned.

1. **Protect entity identity.** The [browser decoder](../golem-inspector/src/protocol/messages.ts) can round 64-bit IDs. Preserve them as integers with full precision through decoding, store keys, sorting, selection, moves and removals. Test that `9007199254740992` and `9007199254740993` remain distinct in the list and details.
2. **Unify space selection.** Let [InspectorProvider](../golem-inspector/src/hooks/useInspector.tsx) own one active space and derive one result set. Remove the multi-space helpers and map-local selector. Test overlapping coordinates, an empty world, a vanished space, zero matches and resync. Verify no filter action sends a new subscription.
3. **Build the Workbench layout, filters and search.** Retain login, target selection, connection state, resync and protocol diagnostics. Replace the [list’s 1,000-row cap](../golem-inspector/src/features/list/EntityList.tsx) with a windowed list that renders visible rows as the user scrolls. Verify 50+ types fit the toolbar, the last of 1,500 matches is reachable and exact ID search works.
4. **Add stars and shortcuts.** Track stars by exact ID in memory. Distinguish a [temporary resync](../golem-inspector/src/api/wsClient.ts) from a disconnected session. Verify star retention on moves and resync, clearing on reconnect, shortcut help, focus return and normal typing.
5. **Add Type Appearance.** Share one resolver for default and custom markers across the UI. Test Save, Cancel, Reset, reload, two targets in one project, isolation across projects, unlabeled targets and unavailable storage.
6. **Connect Follow and density to the map.** Resolve Follow before choosing a fallback space or fitting the camera. Compute a bounded grid only when density is on. Verify cross-space moves without a frame of mixed data, manual overrides, zoom and both XY and XZ projections.
7. **Add copy and export.** Capture the matching records and schema from one ready snapshot. Block export during resync or partial snapshots. Keep normal full decoding limited to [details](../golem-inspector/src/features/detail/EntityDetail.tsx). Decode full exports on demand in batches using the [schema decoder](../golem-inspector/src/protocol/decode.ts). Preserve 64-bit values as decimal strings in JSON, encode bytes as base64 and report decode failures. Test nested values and exports over 1,000 rows while updates arrive and Follow changes spaces.

## Release checks

- Add focused Vitest coverage with each step. Run `npm test`, `npm run typecheck` and `npm run build` in `golem-inspector/`. Leave generated `dist/` out of version control.
- Exercise the live UI at desktop and narrow widths. Verify keyboard-only access, readable markers and responsive filtering under live updates. Confirm no control, reset or empty state can combine spaces.
- Update the [Inspector UI rule](../.cursor/rules/subsystem-integration-inspector-web.mdc) and Unreleased changelog with the implementation. The separate website docs will need a matching update for the new controls and removal of All Spaces.

## Open questions

None remain for this scope.
