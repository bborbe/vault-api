---
spec: ["001-archive-task-index"]
status: draft
created: "2026-12-23T22:30:00Z"
---

# Archived pages refresh without a rebuild: changed-set, watch, fingerprint and page-state scans

<!--
Open questions (resolved from the repo, listed for the reviewer):
- `pkg/changedset.go` `changedPage{dir, name}` holds the page directory and bare stem. An archived page
  needs its full vault-relative directory (`25 Tasks/archive/2026/12/01`) so the delete and the read
  target the right file; the struct therefore needs to carry that directory and whether it is an
  archive page. The prompt states the observable routing, not a field name.
- `pkg/snapshot.go` `classifyExportEntry` / `handleTarEntry` is changed in prompt 1 so archive pages
  are extracted to the export root; nothing further is needed here for the build.
- `pkg/watch.go` `WatchTargets` builds `ops.WatchDir{Dir: cfg.TasksDir, Kind: "task"}`. Whether the
  watcher recurses into subdirectories is owned by the vault-cli `ops` package, so the requirement
  is stated as the observable: a watched archive event updates the archive table or forces a
  rebuild, and never leaves a stale row.
-->

<summary>
- A commit that moves a page into or out of the archive is picked up by the next refresh tick, with no full rebuild.
- Only paths of the exact archive shape count as task changes; stray files under the tasks folder are still ignored.
- The archive lookup table is updated incrementally: an archived page is added or removed by a refresh the same way a live page is.
- The directory fingerprint and the page-state scan notice archive files being added or removed, so the idle backstop cannot miss a move.
- A move out of the archive puts the live row back on the next tick.
- No behaviour change on a vault with no archive folder.
</summary>

<objective>
Teach the incremental refresh, the directory watch, the fingerprint and the page-state scans about `<tasks_dir>/archive/YYYY/MM/DD/` so a committed move live→archive or archive→live is reflected by the next changed-set refresh (no full rebuild), and the index's archive table stays in step with the tree.
</objective>

<context>
Read CLAUDE.md for project conventions.

Read before changing anything:
- `pkg/archive.go` and the archive state on `Index` (`archiveState`, `archiveByID`, `archiveUnreadable`, `archiveNonTerminal`, `scanArchive`, `GetArchivedTask`, `ArchiveState`, `ArchivedEntries`) — created by prompt 1.
- `pkg/changedset.go` — `changedPage`, `ChangedSet`, `ChangedSetBetween`, `changedPages`, `pageFromPath`, `refreshChanged`, `applyChangedWork`, `refreshWork`, `applyChangedPage`, `applyUnparseablePage`, `removeChangedPage`, `rememberRefreshSeen`, `refreshStat` (`changedPage` is used as a map key).
- `pkg/watch.go` — `WatchTargets`, `WatchRefresh`, `applyOneEvent`, `removeOneEvent`, `handleChange`, `refreshChanged`.
- `pkg/fingerprint.go` — `PageFingerprintContext`, `fingerprintDir`, `scanFingerprintDir`, `Fingerprint`.
- `pkg/pagewatch.go` — `ScanPageState`, `ScanPageStateHint`, `scanPageState`, `scanPageDirState`, `ScanPageStateAndFingerprint`, `scanPageDirEntries`, `markdownPageEntries`, `pageStatePathPrefix`, `DiffPageState`, `ApplyPageChange`, `pageDirKind`.
- `pkg/index.go` — `RefreshChanged`, `RefreshChangedNoFingerprint`, `RefreshChangedWithFingerprint`, `refreshBatch`, `generation`.
- `pkg/changedset_test.go`, `pkg/pagewatch_internal_test.go`, `pkg/fingerprint_reuse_internal_test.go`, `pkg/watch_test.go`, `pkg/refresh_batch_test.go` — the existing fixtures and specs for these paths.
- `pkg/handler/task_content_test.go` — the HTTP fixture for the list/read assertions.

Patterns: errors wrapped with `github.com/bborbe/errors`; exported items have GoDoc; Ginkgo v2 / Gomega; `.golangci.yml` funlen 80 / gocognit 20.
</context>

<requirements>
1. Changed-set path mapping (`pkg/changedset.go`):
   - `pageFromPath` accepts `<tasksDir>/archive/YYYY/MM/DD/<name>.md` for the tasks directory only, using `parseArchivePath` from `pkg/archive.go` (exact shape, same rules). Goals and topics directories keep their current one-level-only behaviour.
   - `changedPage` carries enough to tell an archive page from a live one and to address the file: the vault-relative directory it lives in (for an archive page: `25 Tasks/archive/2026/12/01`; for a live page: `25 Tasks`) and the bare stem. Both are map keys in `refreshSeen` and `refreshStat`, so the same stem in the live dir and in an archive date dir are distinct entries.
   - Paths under the tasks dir that are not an exact archive page (`25 Tasks/archive/notes.md`, `25 Tasks/archive/2026/12/01/deeper/x.md`, non-numeric segments) are still ignored and change no row.

2. Apply archive changes (`applyChangedPage` and the batch helpers):
   - An archive page that exists on disk is read through `store.ReadPage(ctx, vaultPath, <archive date dir>, <stem>)` and becomes (or replaces) its `ArchiveEntry` in `archiveByID` (same entry construction as `scanArchive`: identifier, title, slug, path, normalised status, `Unreadable` + `Raw` for unparseable frontmatter or unknown status). It must never touch `i.tasks`, `i.taskByID` or the task sets.
   - An archive page that no longer exists is removed from `archiveByID` (every key that pointed at it).
   - A live task page added/updated/removed behaves exactly as today. A live page removed because it moved into the archive simply leaves no live row; the archive entry arrives as its own changed path in the same diff.
   - Recompute `archiveUnreadable` and `archiveNonTerminal` and publish both archive gauges after the tick.
   - Bump `generation` on a tick that changed archive entries so the list cache invalidates (the existing refresh batch already bumps once per applied tick; make sure an archive-only tick does too).
   - A tick that fails to read an archive page leaves the previous entry in place and marks the refresh partial exactly as a failed live page does (`PendingRefresh`).

3. Directory watch (`pkg/watch.go`):
   - `WatchTargets` covers the archive directories (or their absence is handled by the existing refresh cadence).
   - A watch event for an archive path of the exact shape updates the archive table (upsert or remove) instead of touching the live task row; a delete event for an archive path removes the archive entry.
   - If the watcher does not deliver subdirectory events, the next changed-set refresh must still reflect the move — requirement 1/2 is the backstop and the test in requirement 5 asserts the observable, not the watcher mechanism.
   - Unknown or malformed paths under the tasks dir are ignored.

4. Fingerprint and page-state scans (`pkg/fingerprint.go`, `pkg/pagewatch.go`):
   - `PageFingerprintContext` / `fingerprintDir` / `scanFingerprintDir` and `scanPageState` / `ScanPageStateAndFingerprint` / `scanPageDirEntries` include the markdown pages under `<tasksDir>/archive/YYYY/MM/DD/` in their count, total size, name hash and state map. The state key for an archived page is its vault-relative path (`25 Tasks/archive/2026/12/01/Gamma.md`), so a move live→archive changes both the entry key and the fingerprint even though the byte count is the same.
   - A vault with no archive folder produces the same fingerprint and page state as today (no behaviour change, AC9).
   - `pageDirKind` recognises an archive path as a task page.

5. Tests (Ginkgo v2 / Gomega, throwaway vault with a real git repo using the helpers in `pkg/index_test.go` / `pkg/changedset_test.go`), named so their full text contains `Archive`:
   - A commit that deletes `25 Tasks/Gamma.md` and adds `25 Tasks/archive/2026/12/01/Gamma.md` is accepted by the changed-set path mapper; after one `RefreshChanged` tick the list no longer carries `Gamma` as a live row and `GET /api/v1/tasks/Gamma` still returns 200 (from the archive table); `ArchivedEntries()` holds `Gamma` with the archived path and its status.
   - The reverse commit restores the live row (and removes the archive entry) after one tick.
   - A commit touching `25 Tasks/archive/notes.md` and `25 Tasks/archive/2026/12/01/deeper/x.md` changes no row and no archive entry.
   - A fingerprint / page-state test: the fingerprint and the page state change on a live→archive move and on the reverse.
   - A no-archive-folder test: fingerprint, page state and `QueryTasks` are identical to the pre-change behaviour.

6. Before finishing: re-run `<verification>` and confirm it passes; walk acceptance criterion AC8 against the change.
</requirements>

<constraints>
- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile.
- No new HTTP route and no new request parameter; no new configuration.
- Archive layout matching is exact: `<tasks_dir>/archive/` followed by three numeric segments `YYYY/MM/DD`, then a safe base name ending `.md`. Anything else under `tasks_dir` is ignored.
- An archived page's status is read from its frontmatter. A page with unreadable frontmatter or an unknown status keeps a filename-keyed entry and counts in the warnings and the gauge; it is never dropped.
- Recurring pages are treated by the same rules, with no recurring special case.
- Lock fields (`lock_*`) are neither read nor written here.
- Tests use throwaway vaults in a temp folder and a real git repository, never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega.
- Keep new functions under the `.golangci.yml` funlen 80 / gocognit 20 limits.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run `make precommit` — must pass.

Run `go test -mod=mod ./pkg -run TestVaultApi -ginkgo.focus=Archive -ginkgo.v` — must report at least one spec passed and list the archive refresh cases.
</verification>
