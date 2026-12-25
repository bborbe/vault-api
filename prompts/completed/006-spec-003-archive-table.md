---
status: completed
spec: [003-archive-task-index]
summary: Added the archived task lookup table, fail-closed archive state, archive-aware reads/writes/lists, export extraction, two archive gauges, tests, and changelog entry.
execution_id: 9ca0496e-2cff-5021-866e-a87c7071ef1c-exec-006-spec-003-archive-table
dark-factory-version: dev
created: "2026-12-23T22:30:00Z"
queued: "2026-12-23T21:41:16Z"
started: "2026-12-24T14:36:38Z"
completed: "2026-12-24T15:09:50Z"
---

# Archived task pages: lookup table, lookup fallback, fail-closed state and list visibility

<summary>
- A finished task page moved into the archive folder is still found by identifier, title and slug.
- Archived pages are kept as a small lookup table per page, never as full task rows in memory.
- An archived page that is not finished still appears in the task list, with its real archived path, so the scheduler can see it.
- The task list is unchanged, byte for byte, when the archive folder holds only finished pages.
- Two new gauges report how many archived pages are non-terminal and how many are unreadable.
- While the archive has not been scanned successfully, a lookup that misses the live tasks answers 503 instead of a false 404, and a create writes nothing.
- An archived page with broken frontmatter or an unknown status is never silently dropped: it answers 422 on read and is refused as an existing task on create.
- An archive folder that does not exist is a normal, ready, empty archive.
- No new HTTP route, no new request parameter and no new configuration.
</summary>

<objective>
Make vault-api answer for task pages that `vault-cli`'s cleanup command has moved into `<tasks_dir>/archive/YYYY/MM/DD/`: a lookup by identifier, title or slug resolves an archived page and returns its document with its archived path; an archived non-terminal page stays in the task list; and a lookup that misses the live rows fails closed with 503 until the archive scan has succeeded — so a finished task is never silently "not found" and never recreated as a duplicate.
</objective>

<context>
Read CLAUDE.md for project conventions.

Repo facts verified for this work:
- The Ginkgo suites are `TestVaultApi` (package `pkg`, `pkg/vaultapi_suite_test.go`) and `TestHandler` (package `pkg/handler`, `pkg/handler/handler_suite_test.go`); there is no `TestSuite` test.
- `storage.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)` takes a vault-relative `pagesDir` and a bare page name, so an archived page is read with `pagesDir` = the vault-relative date directory (`25 Tasks/archive/2026/12/01`) and `name` = the filename stem; no new storage method is needed.
- The export path (`pkg/snapshot.go` `classifyExportEntry` / `handleTarEntry`) currently skips every nested file under the tasks dir, so archive pages are extracted to the export root per requirement 5.

Read before changing anything:
- `pkg/index.go` — `Config`, `Index`, `NewIndex`, `buildTasks`, `buildTasksFromExport`, `parseExportedTaskPage`, `taskItem` (unexported, takes `page *domain.Page`, body, open questions, root; projects lock fields via `applyLockFields`), `openQuestionsFromContent`, `registerTask`, `slugify`, `QueryTasks`, `TaskParts`, `TaskPartRows`, `QueryTaskPart`, `queryOwnTasks`, `queryOwnTasksWithGeneration`, `GetTask`, `publishIfUnmoved`, `buildResult`, `readPages`, `listMarkdownFiles`.
- `pkg/index_snapshot.go` — read it for context only: `IndexSnapshotBody` persists `Tasks`/`Goals`/`Topics` and `RefreshSeen`; the archive fields must be plain data that a later prompt (007) can persist in a snapshot. Do not change the snapshot in this prompt.
- `pkg/model.go` — `TaskItem`, `IsTerminalStatus`, `ListResponse`.
- `pkg/metrics.go` — `Metrics`, `NewMetrics`, the `vault_api_open_tasks` gauge with `ConstLabels{instance_stage, vault}`, `SetOpenTasks`.
- `pkg/attached.go` — `NewNoopMetrics` and `noopMetrics`.
- `pkg/snapshot.go` — `exportCommit`, `classifyExportEntry`, `handleTarEntry`, `untar`.
- `pkg/task_pages.go` — `taskPageSet`, `captureParseFunc`.
- `pkg/changedset.go` — `pageFromPath`, `changedPage`, `applyChangedPage` (prompt 2 extends these; leave the mapping to it).
- `pkg/handler/write.go` — `writeDeps`, `loadDocument`, `loadReadDocument`, `loadAttachedWriteDocument`, `loadAttachedDocument`, `readDocument`, `document`, `writeJSON`.
- `pkg/handler/task_content.go` — `handleGetTaskDocument`, `serveWorkingTreeDocument`, `loadCommittedDocument`, `handleCreateTask`, `answerOccupiedPath`, `occupantAtPath`, `prepareCreateFrontmatter`, `writeTaskExists`.
- `pkg/handler/handler.go` — `NewHandler`, `registerAPIRoutes`, `handleListTasks`, `writeTaskList`.
- `pkg/handler/document_cache.go` — `cachedWorkingTreeDocument`, `resolveWorkingTreeTask`, `writeWorkingTreeDocument`: the cache resolves live rows only and a miss falls through to the load path, so it needs no archive change; `readDocument` is the function that turns an indexed `TaskItem` into a `document` and it currently calls `store.ReadPage(ctx, vaultPath, tasksDir, item.Title)` — for an archived item the page directory is `path.Dir(item.Path)`.
- `pkg/handler/lock.go` — `resolveLockTask`: the lock routes resolve live rows only and are NOT changed by this prompt.
- `pkg/handler/task_content_test.go` and `pkg/handler/write_test.go` — the throwaway-vault fixture (`NewIndex` + `handler.NewHandler` + `httptest.NewRecorder`), `fakeWriter`, `fakeMetrics`.
- `pkg/index_test.go` — `initGitRepo`, `commitAll`, `writeFile`, and the `TestVaultApi` Ginkgo suite.
- `pkg/build_peak_allocation_test.go` — the `runtime/metrics` heap sampling pattern used later by prompt 4.
- `pkg/metrics_gauge_test.go` — how a gauge value is read in a test.

Patterns this codebase uses: errors wrapped with `github.com/bborbe/errors` (`errors.Wrapf(ctx, err, ...)`); every exported type/method carries GoDoc; tests are Ginkgo v2 / Gomega; `.golangci.yml` enforces funlen 80 and gocognit 20, so split helpers rather than growing a function past the limits.
</context>

<requirements>
1. Create `pkg/archive.go` with the archive table's types and path matcher, all exported items carrying GoDoc:
   - `type ArchiveState int` with constants `ArchiveNotLoaded`, `ArchiveReady`, `ArchiveUnavailable`, in that order so `ArchiveNotLoaded` is the zero value.
   - `type ArchiveEntry struct` with fields: `TaskIdentifier string`, `Title string`, `Slug string`, `Path string` (vault-relative, forward slashes, e.g. `25 Tasks/archive/2026/12/01/Beta.md`), `Status string` (normalised), `Unreadable bool`, `Raw []byte` (populated only when `Unreadable` is true — the raw page bytes, so an identifier carried only in broken bytes can still be matched). Nothing else is retained: no body, no full `TaskItem`, no goals/topics arrays.
   - `func parseArchivePath(tasksDir, rel string) (dateDir, name string, ok bool)`: accepts exactly `<tasksDir>/archive/YYYY/MM/DD/<name>.md` where the three date segments are all ASCII digits (4/2/2 digits), `<name>` is non-empty, contains no `/` or `\` or `..` segment, and ends in `.md`. Returns the vault-relative date directory (`25 Tasks/archive/2026/12/01`) and the bare stem. Everything else under the tasks dir is rejected: `archive/notes.md`, `archive/2026/12/01/deeper/x.md`, non-numeric segments, missing `.md`, path traversal.
   - `func archivePath(tasksDir, dateDir, name string) string` (or equivalent) building the vault-relative archived path from the same pieces, so path shape is defined once.

2. Add the archive scan: `func (i *Index) scanArchive(ctx context.Context, root string) (map[string]ArchiveEntry, int, error)` — reads `<root>/<cfg.TasksDir>/archive/YYYY/MM/DD/*.md` directly from disk (the same `root` the task build reads: the export root or the live vault tree), walking only regular `.md` files that `parseArchivePath` accepts.
   - Missing archive folder (`os.IsNotExist`) → `nil` error with zero entries; the caller marks the archive `ArchiveReady`.
   - Any other read failure, including `25 Tasks/archive` being a regular file rather than a directory → non-nil error; the caller marks the archive `ArchiveUnavailable`.
   - Per page: title is the filename stem, slug is `slugify(title)`, `Path` is the archived path. Parse the frontmatter with `storage.ParseFrontmatterMap`. Read `task_identifier` verbatim; normalise `status` with `domain.NormalizeTaskStatus`.
   - A page whose frontmatter fails to parse OR whose status is absent/not a known value keeps an entry with `Unreadable: true`, `Status: ""`, `TaskIdentifier` empty when unreadable, and `Raw` holding the page bytes. It is never dropped.
   - A page with readable frontmatter and a known status (terminal or non-terminal) is an ordinary entry with `Unreadable: false`.
   - The returned map is keyed the same way live tasks are keyed (`registerTask`): `TaskIdentifier` when non-empty, `Title`, and `Slug`. Keys must be unique per archived page; if two archived pages collide on a key, the later path (sorted order) wins deterministically.

3. Add index state and accessors in `pkg/index.go`:
   - Fields on `Index`: `archiveState ArchiveState`, `archiveByID map[string]ArchiveEntry`, `archiveUnreadable int`, `archiveNonTerminal int` (guarded by `i.mu` like `tasks`/`taskByID`).
   - `NewIndex` initialises `archiveState: ArchiveNotLoaded` and an empty `archiveByID` map. A fresh index is therefore NOT ready.
   - Keep the archive fields plain data (`ArchiveEntry` with no maps or channels) so prompt 007 can persist them in an index snapshot; do not change `pkg/index_snapshot.go` in this prompt.
   - `buildResult` carries the archive results (`archiveByID`, `archiveState`, `archiveUnreadable`, `archiveNonTerminal`); `readPages` runs the archive scan against the same `root` and sets `ArchiveReady` on success, `ArchiveUnavailable` on scan error. An archive scan error must NOT fail the build: the rest of the index keeps serving and `Readiness` is unaffected.
   - `publishIfUnmoved` swaps the archive state in with the task/goal/topic results, on both the publish and the abandonment paths as the existing fields are handled.
   - Exported accessors under `i.mu.RLock()`, each with GoDoc:
     - `func (i *Index) ArchiveState() ArchiveState`
     - `func (i *Index) GetArchivedTask(id string) (ArchiveEntry, bool)` — resolves by identifier, title or slug.
     - `func (i *Index) ArchivedEntries() []ArchiveEntry` — every entry, sorted by `Path` (tests and gauges).
     - `func (i *Index) ArchiveUnreadableCount() int` and `func (i *Index) ArchiveNonTerminalCount() int`.
   - `archiveNonTerminal` counts readable entries whose status is not terminal (`IsTerminalStatus` false). Unreadable entries count only in `archiveUnreadable`.

4. Publish the two gauges from the index: call the metric setters wherever `SetOpenTasks` is called (build publish and changed-set refresh), with the values above.

5. Export path (`pkg/snapshot.go`): `classifyExportEntry` currently reports every nested file under the tasks dir as `isNested` and `handleTarEntry` skips it without writing it. Change the export extraction so a nested regular file under `<tasksDir>/archive/` that `parseArchivePath` accepts is written to the export root at its own relative path (the same write the other non-captured files get, via the `jobs` worker channel), while every other nested file under the tasks dir stays skipped exactly as today. The top-level task capture (`isCapture` → `taskPages`) is unchanged.

6. Metrics (`pkg/metrics.go`): add a narrow `ArchiveMetrics` interface with
   - `SetArchiveUnreadablePages(count int)`
   - `SetArchiveNonterminalPages(count int)`
   and embed it in `Metrics`. Register two `prometheus.NewGauge`s with `ConstLabels{"instance_stage": instanceStage, "vault": vault}` (same shape as `vault_api_gitrest_write_stalled`):
   - `vault_api_archive_unreadable_pages` — "Number of archived task pages whose frontmatter could not be parsed or whose status is unknown."
   - `vault_api_archive_nonterminal_pages` — "Number of archived task pages whose status is neither completed nor aborted."
   Pre-initialise both at 0 in `NewMetrics`. Implement both on `metrics`, on `noopMetrics` (`pkg/attached.go`), and on every test type implementing `Metrics` (`fakeMetrics`, `countingMetrics`, and any others `go build ./...` reports).

7. Handler lookup fallback. Add one shared helper (e.g. `resolveArchivedTask` in `pkg/handler/write.go`) and call it wherever a task lookup misses the live rows: `loadDocument`, `loadReadDocument` (primary branch routes through `loadDocument`), `loadAttachedWriteDocument`, `loadAttachedDocument`, `loadCommittedDocument`. Order is live rows first, then the archive table:
   - `GetArchivedTask(id)` hit with `Unreadable` true → 422 `{"error":"invalid_frontmatter","reason":"...","path":"<archived path>"}` naming the archived path. Never 404.
   - Hit with a readable entry → read the page from disk through `deps.store.ReadPage(ctx, vaultPath, path.Dir(entry.Path), entry.Title)` (pagesDir is the vault-relative archive date directory, e.g. `25 Tasks/archive/2026/12/01`; name is the bare stem) and build the `TaskItem` through the existing index projection: `taskItem` is unexported in package `pkg`, so add one exported method on `Index`, e.g. `func (i *Index) ArchivedTaskItem(page *domain.Page) (TaskItem, string, bool)`, that runs `i.taskItem(page, string(page.Content), questions, i.cfg.VaultPath)` with the open questions parsed the same way `upsertTaskPage` does (`openQuestionsFromContent`) — so the single-task read returns the same document shape as a live page, including the lock-field projection. The item carries `Path` = archived path (from `relPath(root, page.FilePath)`), `Title` = `entry.Title`, `ID` = `entry.TaskIdentifier` when present else `entry.Slug`, `Status` = `entry.Status`. `readDocument` must read an archived item with `path.Dir(item.Path)` as the pagesDir (`store.ReadPage(ctx, vaultPath, path.Dir(item.Path), item.Title)`) — it currently passes `tasksDir`, which would read the live path and fail. A disk read or parse failure after an index hit answers 500 `read_failed` naming the archived path, never 404.
   - Miss: `ArchiveState() == ArchiveReady` → the existing 404 `{"error":"not_found"}`; `ArchiveState()` is `ArchiveNotLoaded` or `ArchiveUnavailable` → 503 `{"error":"archive_index_unavailable"}`. Apply this on the read routes (`GET /api/v1/tasks/{id}`, `?ref=` committed read) and on the write routes' load path, so a write to an unknown id also fails closed with 503 instead of 404 while the archive is not ready.
   - Attached-vault lookups use the attached index's archive table the same way (`GetAttachedTaskInVault` / `GetAttachedTask` fall through to the matching index's archive).

8. Task list includes archived non-terminal pages only. For each served index, archived entries that are readable and non-terminal are built on demand from the page on disk (same `ReadPage` + `taskItem` path as requirement 7), carry their archived `Path`, and are appended after the live rows. They pass the same `TaskFilter` predicates as live rows (status, phase, assignee, flag, running, due, updated_since, vault, etc.), count in `total`, and appear in `items`. Archived finished pages and unreadable entries never appear in `items`, `total` or the list cache. With only finished archived pages the list response body is byte-identical to the same vault without the archive folder.
   - Extend `QueryTasks`, `TaskParts`, `QueryTaskPart` and `TaskPartRows` consistently so every list route sees the same rows; the per-part cache is keyed on `generation`, and the index must bump `generation` when archive content changes (prompt 2 does this for refreshes; a build already bumps it).
   - The built archived rows are NOT stored on the index — they are rebuilt per list call.

9. Tests (Ginkgo v2 / Gomega, throwaway vaults in a temp dir, never a real vault):
   - `pkg/handler` HTTP spec named so its full text contains `Archive`, covering AC1: vault with live `25 Tasks/Alpha.md` and archived `25 Tasks/archive/2026/12/01/Beta.md` (`status: completed`, `task_identifier: 11111111-2222-3333-4444-555555555555`). Assert `GET /api/v1/tasks/11111111-2222-3333-4444-555555555555`, `GET /api/v1/tasks/Beta` and `GET /api/v1/tasks/beta` each answer 200 with `id` `11111111-2222-3333-4444-555555555555` and `title` `Beta`. Assert `GET /api/v1/tasks` and `GET /api/v1/tasks?status=completed` return `Alpha` only, `total` counts live rows only, and the body does not contain `Beta`. Assert the list body is byte-identical to the same fixture without the archive folder. Add `25 Tasks/archive/2026/12/01/Delta.md` with `status: in_progress`: `GET /api/v1/tasks` and `?status=in_progress` contain `Delta` with `path` `25 Tasks/archive/2026/12/01/Delta.md`, `total` counts it, and `vault_api_archive_nonterminal_pages{vault}` reads 1.
   - `pkg/handler` spec covering AC2 (named so its full text contains `Archive`): (a) `25 Tasks/archive` as a regular file; (b) a fresh index whose archive scan has not run. Under each, `GET /api/v1/tasks/unknown-id` returns 503 `{"error":"archive_index_unavailable"}` and `POST /api/v1/tasks` with a new title and identifier returns 503 and writes no file. With `25 Tasks/archive` removed, an unknown id returns 404 and the create returns 201. The spec logs each observed status code to `ginkgo.GinkgoWriter` (so the verification grep sees `503`, `404` and `201`).
   - `pkg/handler` spec covering AC3 (named so its full text contains `Archive`): archived `25 Tasks/archive/2026/12/01/Broken.md` with malformed frontmatter and `Odd.md` with an unknown status. Assert `GET /api/v1/tasks/Broken` returns 422 `invalid_frontmatter` naming the archived path (never 404); `POST /api/v1/tasks` with title `Broken` returns 409 `task_exists` naming the archived path and writes nothing; `POST /api/v1/tasks` with a `task_identifier` whose bytes appear in `Broken.md` returns 409 naming the archived path; the unreadable count is 2 in the list `warnings` and in `vault_api_archive_unreadable_pages`.
   - `pkg` unit tests for `parseArchivePath` (table test over accepted and rejected shapes) and for `scanArchive` over a temp tree (missing folder → ready/empty; regular file → error; unreadable entry retained with Raw), in specs whose full text contains `Archive` so `-ginkgo.focus=Archive` selects them.
   - One test that reads an archived page through the real `storage.NewPageStorage` (as `pkg/handler/task_content_test.go` does) to prove the `pagesDir` argument is the archive date directory.

10. Before finishing: re-run `<verification>` and confirm it passes; walk each acceptance criterion touched by this prompt (AC1, AC2, AC3) against the change.
</requirements>

<constraints>
- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile. The memory-footprint goal's merged functions stay intact.
- No new HTTP route and no new request parameter; the only new responses are the 503 `archive_index_unavailable` error body on the existing task routes, the 500 `read_failed` body on a disk read or parse failure after an index hit (a move-back failure is prompt 3's `archive_move_failed`, a different operation), and the existing 409 `task_exists` / 422 `invalid_frontmatter` bodies naming an archived path. Two new gauges: `vault_api_archive_unreadable_pages{vault}` and `vault_api_archive_nonterminal_pages{vault}`.
- No new configuration and no dependency on a new `vault-cli` release: vault-api scans `<tasks_dir>/archive/YYYY/MM/DD/` whenever the folder exists. `archive.enabled` and `archive.after_days` belong to vault-cli's cleanup command only.
- Archive layout matching is exact: `<tasks_dir>/archive/` followed by three numeric segments `YYYY/MM/DD`, then a safe base name ending `.md`. Anything else under `tasks_dir` is ignored.
- An archived page's status is read from its frontmatter. A page with unreadable frontmatter or an unknown status keeps a filename-keyed entry and counts in the warnings and the gauge; it is never dropped.
- Recurring pages are never moved by the cleanup command; vault-api treats any archived page by the same rules, with no recurring special case.
- Lock fields (`lock_*`) are not read or written by the archive scan; the projected item goes through the existing `taskItem` (which applies `LockEnabled`), and the lock routes (`pkg/handler/lock.go`) are out of scope and keep resolving live rows only.
- Tests use throwaway vaults in a temp folder and a real git repository (or the existing git fixture helpers), never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega.
- Keep new functions under the `.golangci.yml` funlen 80 / gocognit 20 limits by splitting helpers.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` — must pass.

Run `go test -mod=mod ./pkg -run TestVaultApi -ginkgo.focus=Archive -ginkgo.v` — must report at least one spec passed and list the archive cases.

Run `go test -mod=mod ./pkg/handler -run TestHandler -ginkgo.focus=Archive -ginkgo.v` — must report at least one spec passed and list the archive cases.

Run `go test -mod=mod ./pkg/handler -run TestHandler -ginkgo.focus=Archive -ginkgo.v 2>&1 | grep -c '503'` — must be greater than 0 (the fail-closed case logs the observed status codes).
</verification>
