---
status: completed
spec: [003-archive-task-index]
summary: Taught changed-set refresh, watch, fingerprint/page-state scans and snapshot warm start about the exact archive layout, with tests and changelog.
execution_id: 9ca0496e-2cff-5021-866e-a87c7071ef1c-exec-007-spec-003-archive-refresh
dark-factory-version: dev
created: "2026-12-23T22:30:00Z"
queued: "2026-12-23T21:41:16Z"
started: "2026-12-24T15:09:52Z"
completed: "2026-12-24T15:27:34Z"
---

# Archived pages refresh without a rebuild: changed-set, watch, fingerprint and page-state scans

<summary>
- A commit that moves a page into or out of the archive is picked up by the next refresh tick, with no full rebuild.
- Only paths of the exact archive shape count as task changes; stray files under the tasks folder are still ignored.
- The archive lookup table is updated incrementally: an archived page is added or removed by a refresh the same way a live page is.
- The directory fingerprint and the page-state scan notice archive files being added or removed, so the idle backstop cannot miss a move.
- A move out of the archive puts the live row back on the next tick.
- A warm start from a snapshot restores the archive table and its ready state with the live rows, so a restart never turns archived lookups into a permanent 503.
- A snapshot without a ready archive table is rejected, so the caller full-builds and scans the archive.
- No behaviour change on a vault with no archive folder.
</summary>

<objective>
Teach the incremental refresh, the directory watch, the fingerprint and the page-state scans about `<tasks_dir>/archive/YYYY/MM/DD/` so a committed move live→archive or archive→live is reflected by the next changed-set refresh (no full rebuild), and the index's archive table stays in step with the tree.
</objective>

<context>
Read CLAUDE.md for project conventions.

Repo facts verified for this work:
- `pkg/changedset.go` `changedPage{dir, name}` holds the page directory and bare stem; an archived page needs its full vault-relative directory (`25 Tasks/archive/2026/12/01`) so the delete and the read target the right file. Carry that directory and whether it is an archive page on the struct.
- `pkg/snapshot.go` `classifyExportEntry` / `handleTarEntry` is changed in prompt 1 so archive pages are extracted to the export root; nothing further is needed here for the build.
- `pkg/watch.go` `WatchTargets` builds `ops.WatchDir{Dir: cfg.TasksDir, Kind: "task"}` and is left unchanged: recursion into subdirectories is owned by the vault-cli `ops` package.

Read before changing anything:
- `pkg/archive.go` and the archive state on `Index` (`archiveState`, `archiveByID`, `archiveUnreadable`, `archiveNonTerminal`, `scanArchive`, `GetArchivedTask`, `ArchiveState`, `ArchivedEntries`) — created by prompt 1.
- `pkg/changedset.go` — `changedPage`, `ChangedSet`, `ChangedSetBetween`, `changedPages`, `pageFromPath`, `refreshChanged`, `applyChangedWork`, `refreshWork`, `applyChangedPage`, `applyUnparseablePage`, `removeChangedPage`, `rememberRefreshSeen`, `refreshStat` (`changedPage` is used as a map key).
- `pkg/watch.go` — `WatchTargets`, `WatchRefresh`, `applyOneEvent`, `removeOneEvent`, `handleChange`, `refreshChanged`.
- `pkg/fingerprint.go` — `PageFingerprintContext`, `fingerprintDir`, `scanFingerprintDir`, `Fingerprint`.
- `pkg/pagewatch.go` — `ScanPageState`, `ScanPageStateHint`, `scanPageState`, `scanPageDirState`, `ScanPageStateAndFingerprint`, `scanPageDirEntries`, `markdownPageEntries`, `pageStatePathPrefix`, `DiffPageState`, `ApplyPageChange`, `pageDirKind`.
- `pkg/index.go` — `RefreshChanged`, `RefreshChangedNoFingerprint`, `RefreshChangedWithFingerprint`, `refreshBatch`, `generation`.
- `pkg/changedset_test.go`, `pkg/pagewatch_internal_test.go`, `pkg/fingerprint_reuse_internal_test.go`, `pkg/watch_test.go`, `pkg/refresh_batch_test.go` — the existing fixtures and specs for these paths.
- `pkg/index_snapshot.go` — `IndexSnapshotFormat` (2), `IndexSnapshotHeader` (`LockEnabled`), `IndexSnapshotBody`, `ExportSnapshot`, `ValidateSnapshotHeader`, `validateRestoredPages`, `WarmStart`, `installSnapshot`; `pkg/index_snapshot_test.go` and `pkg/lock_snapshot_test.go` — the snapshot fixtures. `installSnapshot` currently restores tasks/goals/topics only and `validateRestoredPages` accepts a `RefreshSeen` page only in `TasksDir`/`GoalsDir`/`TopicsDir` — both must learn about the archive table and archive date directories.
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
   - `WatchTargets` stays unchanged (it already names `cfg.TasksDir`); do not add archive directories to it.
   - A watch event for an archive path of the exact shape updates the archive table (upsert or remove) instead of touching the live task row; a delete event for an archive path removes the archive entry.
   - When the watcher delivers no subdirectory events, the next changed-set refresh reflects the move through requirements 1 and 2; the test in requirement 5 asserts the observable (the row set after the tick), not the watcher mechanism.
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

5. Snapshot warm start (`pkg/index_snapshot.go`):
   - `IndexSnapshotBody` gains `Archive []ArchiveEntry` and `ArchiveState ArchiveState`; bump `IndexSnapshotFormat` from 2 to 3 (a shape change; old snapshots are discarded and rebuilt once — update the fixtures in `pkg/index_snapshot_test.go` that build a header by hand so they use `IndexSnapshotFormat`).
   - `ExportSnapshot` copies `archiveByID` entries sorted by `Path` and `archiveState`; nothing else changes in the header (the `LockEnabled` check stays as it is — archive entries carry no lock fields).
   - `installSnapshot` restores `archiveByID`, `archiveState`, `archiveUnreadable` and `archiveNonTerminal` (recomputed from the restored entries) and publishes the two archive gauges after releasing the lock, the same way `SetOpenTasks` is published today.
   - `WarmStart` rejects a snapshot whose `ArchiveState != ArchiveReady` with `ErrSnapshotRejected` (so the caller runs a full build and scans the archive); a snapshot whose `ArchiveState` is not one of the three defined values is rejected too. The catch-up (`RefreshChangedNoFingerprint`) then applies any archive pages in the change set through requirement 2.
   - `validateRestoredPages` accepts a `RefreshSeen` page whose `Dir` is either a configured page directory or an exact archive date directory `<tasksDir>/archive/YYYY/MM/DD` that `parseArchivePath` accepts (the same rule `pageFromPath` enforces), and rejects anything else. Also reject an archive entry whose `Path` does not satisfy `parseArchivePath` or whose `Title` is not a bare page name — the snapshot file is untrusted input.
6. Tests (Ginkgo v2 / Gomega), added to requirement 5's list and named so their full text contains `Archive`:
   - A warm start from a snapshot written by a built index that has archived pages: `GetArchivedTask` resolves the archived page after `WarmStart`, `ArchiveState()` is `ArchiveReady`, the two archive gauges read the restored counts, and a handler read of the archived title answers 200 (never 503 `archive_index_unavailable`).
   - A snapshot whose `ArchiveState` is `ArchiveUnavailable` or `ArchiveNotLoaded` is rejected by `WarmStart` with `IsSnapshotRejected`.
   - `validateRestoredPages` accepts a `RefreshSeen` entry in `25 Tasks/archive/2026/12/01` and rejects one in `25 Tasks/archive/notes` or `25 Tasks/archive/2026/12/01/deeper`; a snapshot archive entry with a path outside the exact archive shape is rejected.

7. Before finishing: re-run `<verification>` and confirm it passes; walk acceptance criteria AC4 and AC5 (the no-archive-folder behaviour is checked too) against the change.
</requirements>

<constraints>
- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile.
- No new HTTP route and no new request parameter; no new configuration.
- Archive layout matching is exact: `<tasks_dir>/archive/` followed by three numeric segments `YYYY/MM/DD`, then a safe base name ending `.md`. Anything else under `tasks_dir` is ignored.
- An archived page's status is read from its frontmatter. A page with unreadable frontmatter or an unknown status keeps a filename-keyed entry and counts in the warnings and the gauge; it is never dropped.
- Recurring pages are treated by the same rules, with no recurring special case.
- Lock fields (`lock_*`) are not read or written by the archive entries; the snapshot's existing `LockEnabled` header check and lock-field projection stay as they are, and the lock routes (`pkg/handler/lock.go`) are out of scope.
- Tests use throwaway vaults in a temp folder and a real git repository, never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega.
- Keep new functions under the `.golangci.yml` funlen 80 / gocognit 20 limits.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` — must pass.

Run `go test -mod=mod ./pkg -run TestVaultApi -ginkgo.focus=Archive -ginkgo.v` — must report at least one spec passed and list the archive refresh and warm-start cases.

Run `go test -mod=mod ./pkg -run TestVaultApi -ginkgo.focus="Snapshot" -ginkgo.v` — must report at least one spec passed (the existing snapshot and lock-snapshot specs still pass with the bumped format).
</verification>
