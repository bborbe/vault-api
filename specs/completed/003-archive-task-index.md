---
status: completed
approved: "2026-12-23T21:10:26Z"
generating: "2026-12-23T21:32:37Z"
prompted: "2026-12-23T21:32:37Z"
verifying: "2026-12-24T15:27:34Z"
completed: "2026-12-24T15:27:42Z"
branch: dark-factory/archive-task-index
task: 9ca0496e-2cff-5021-866e-a87c7071ef1c
---

## Summary

- Finished task pages move into a dated subfolder of the tasks folder (`<tasks_dir>/archive/YYYY/MM/DD/`), as designed in `[[Lock Inside the Task File and Archive for Finished Tasks]]` § 8. vault-api today reads only the top folder, so an archived task disappears from its index.
- With a finished task missing from the index, a lookup by identifier misses and a create or reopen for the same task writes a second file and runs the finished task again. That is the main risk this change closes.
- vault-api keeps a small archive lookup table — identifier, title, slug, path and status per archived page — and reads the page from disk when asked; archived pages are never held as full task rows.
- A lookup by identifier, filename or slug resolves an archived page and the single-task read returns its document, with its path under `<tasks_dir>/archive/YYYY/MM/DD/`.
- The task list excludes archived finished pages; an archived page that is not finished stays listed like a live row with its real path, so the scheduler sees it.
- Until the archive scan has succeeded, a lookup that misses the live rows fails closed instead of answering "not found".
- A warm start from an index snapshot restores the archive table with the live rows and rejects a snapshot that carries no ready archive, so the fail-closed answer never sticks after a restart.
- The pull-side change emitter publishes nothing for a page moved into the archive (the executor never spawns a finished task; an upsert would re-add a dead view entry and a tombstone per page would flood the task topic) and exactly one upsert for a page moved back to the live folder.

This is part 1 (read side) of the archive work. The write side (create/reopen move-back, heal, race safety), the 40,000-page memory test and the README/CHANGELOG tail are spec 004 (build 2, not yet created).

## Problem

The archive job (`bborbe/vault-cli`) moves a task page from `<tasks_dir>/<name>.md` into `<tasks_dir>/archive/YYYY/MM/DD/<name>.md` once it has been completed or aborted for longer than `after_days`, with no live lock and its goal finished.

vault-api does not see those pages: it lists the tasks folder one level deep, its changed-set path mapper drops any name containing `/`, and its directory fingerprint, page-state watch and stability scans read the top folder only.

The visible failure is not a 404 in a listing: `agent-task-controller` resolves a task by identifier through the single-task read and, on a miss, creates the page. The duplicate-identifier guard on create also asks the index, which misses an archived page, so the same finished task is created a second time and runs again.

## Goal

vault-api answers for archived task pages without holding them in memory like live pages:

- a lookup by `task_identifier`, filename title or slug resolves an archived page and the single-task read returns its document, with its path under `<tasks_dir>/archive/YYYY/MM/DD/`;
- while the archive has not been scanned successfully, a lookup that misses the live rows answers 503, never 404;
- a warm start from a snapshot serves the archive table the snapshot carries, and a snapshot without a ready archive is rejected so a full build scans the archive;
- a move into or out of the archive is seen by the next changed-set refresh with no full rebuild;
- 40,000 archived finished pages cost a bounded, small amount of memory, and the live list response is unchanged; an archived page that is not finished appears in the list with its archived path;
- a move into the archive publishes no task event and a move back publishes exactly one upsert.

## Non-goals

- The write side: create/reopen move-back, healing a non-terminal archived page, and the race with the cleanup move — spec 004 (build 2, not yet created).
- The 40,000-page memory test, README and CHANGELOG tail — spec 004 (build 2, not yet created).
- The lock fields and lock routes (`lock_id`, `lock_valid_until`, lock commits): archive entries keep no lock fields, and the lock routes (`pkg/handler/lock.go`) keep resolving live rows only.
- Moving pages into the archive: that is `bborbe/vault-cli`'s cleanup command. vault-api only reads archived pages here.
- Changing the task list shape or filters: archived finished pages stay excluded; an archived page that is not finished is listed as a row with its real path (the scheduler must see it), with the same filters, cache and response shape.
- Seibert vaults, or switching archiving on for any vault.
- The git-rest write path: nothing here writes.
- Goals, topics, objectives, decisions and daily notes — only task pages are archived.

## Acceptance Criteria

- [ ] **Archived pages resolve on the read surface and stay out of the list.** In a throwaway vault with one live page `Alpha.md` and one archived page `25 Tasks/archive/2026/12/01/Beta.md` (status `completed`, `task_identifier: 11111111-2222-3333-4444-555555555555`), HTTP requests through the service router: `GET /api/v1/tasks/11111111-2222-3333-4444-555555555555`, `GET /api/v1/tasks/Beta` and `GET /api/v1/tasks/beta` each return 200 with `id` `11111111-2222-3333-4444-555555555555` and `title` `Beta`; `GET /api/v1/tasks` (no filter) and `GET /api/v1/tasks?status=completed` return `Alpha` only, their `total` counts live rows only, and the response body does not contain `Beta`; the list body is byte-identical to the same vault without the archive folder. With a second archived page `25 Tasks/archive/2026/12/01/Delta.md` whose status is `in_progress`, `GET /api/v1/tasks` and `GET /api/v1/tasks?status=in_progress` contain `Delta` with `path` `25 Tasks/archive/2026/12/01/Delta.md` and `total` counts it, and the `vault_api_archive_nonterminal_pages{vault}` gauge reads 1. The test fails if the archive lookup is removed (the three reads then return 404), if archived finished rows are added to the list (the body then contains `Beta`), or if the non-terminal archived page is left out of the list. — evidence: `go test ./pkg/... -run TestVaultApi -ginkgo.focus=Archive -ginkgo.v` reports ≥ 1 spec passed and lists the named case; the test asserts the three 200 answers, the body assertions and the gauge reading.
- [ ] **A lookup fails closed until the archive scan succeeded.** Two triggers, both uid-independent: (a) `25 Tasks/archive` is a regular file instead of a directory, so the scan fails for any user; (b) a fresh index whose archive scan has not run yet. With either, `GET /api/v1/tasks/unknown-id` returns 503 with `{"error":"archive_index_unavailable"}` and `POST /api/v1/tasks` with a new title and identifier returns 503 and writes no file (`git status --porcelain` in the fixture is empty). With `25 Tasks/archive` removed (no archive folder at all) the archive is ready-and-empty: an unknown id returns 404 and the create returns 201. — evidence: the same `go test` invocation lists the named case and the test logs the observed status codes and the `git status` line (empty) it asserted, so `-ginkgo.v` output shows `503`, `404` and `201` and the empty status line.
- [ ] **Unreadable archived pages are protected, never skipped silently.** An archived page `25 Tasks/archive/2026/12/01/Broken.md` with malformed frontmatter and an archived page `Odd.md` with an unknown status each keep an entry keyed by filename: `GET /api/v1/tasks/Broken` returns 422 `invalid_frontmatter` naming the archived path (never 404), `POST /api/v1/tasks` with title `Broken` returns 409 `task_exists` naming the archived path and writes nothing, `POST /api/v1/tasks` with a `task_identifier` whose bytes appear in `Broken.md` returns 409 naming the archived path, and the archive unreadable count is 2 in the index warnings and in the `vault_api_archive_unreadable_pages` gauge. — evidence: the same `go test` invocation lists the named case and the test logs the status codes and the count it asserted.
- [ ] **A move into or out of the archive is seen without a full rebuild.** A commit that deletes `25 Tasks/Gamma.md` and adds `25 Tasks/archive/2026/12/01/Gamma.md` is accepted by the changed-set path mapper (`<dir>/archive/YYYY/MM/DD/<name>.md` maps to a task change); after one refresh tick the list no longer carries `Gamma` and `GET /api/v1/tasks/Gamma` still returns 200. The reverse commit puts the live row back. A path under `tasks_dir` that is not an exact `archive/YYYY/MM/DD/<name>.md` page (e.g. `archive/notes.md`, `archive/2026/12/01/deeper/x.md`) is ignored and changes no row. — evidence: the same `go test` invocation lists the named cases and asserts the row set before and after each tick.
- [ ] **A warm start keeps the archive table, and a snapshot without a ready archive is rejected.** A snapshot exported by an index whose archive scan succeeded carries the archive entries and the ready state; a new index warmed from it serves `GET /api/v1/tasks/Beta` (archived) with 200 and never answers 503 `archive_index_unavailable`, and the two archive gauges read the restored counts. A snapshot whose archive state is not `ArchiveReady` is rejected (`IsSnapshotRejected`) and the caller full-builds; a snapshot whose `RefreshSeen` or archive entry names a directory outside the exact archive shape is rejected. — evidence: `go test ./pkg -run TestVaultApi -ginkgo.focus="Archive" -ginkgo.v` lists the named case and the test logs the observed status code and gauge readings it asserted.
- [ ] **A move into the archive publishes no task event; a move back publishes exactly one upsert.** On a fixture vault with a finished task page `25 Tasks/Probe Task.md` (`status: completed`, identifier `11111111-2222-3333-4444-555555555555`), the pull-side emitter (`pkg/emitter.go`) publishes: (a) no event for one commit that deletes the live page and adds `25 Tasks/archive/2026/12/15/Probe Task.md` with the same identifier — 0 changed, 0 deleted; (b) no event when that move also changes the page content (same identifier); (c) one tombstone for the old identifier only, and no upsert, when the archived copy carries a different identifier; (d) nothing for the archive add of a move split over two commits, then one tombstone for the later live delete; (e) exactly one upsert (live path, reopened content) and no tombstone for a move back from the archive to the live folder in one commit; (f) nothing for the archive delete of a move back split over two commits, then exactly one upsert for the live add; (g) nothing for changes confined to `archive/`; (h) the live upsert and no tombstone when a page is moved into the archive and recreated live in the same diff; (i) a tombstone when the added archive page does not parse (the move cannot be matched); (j) a deleted live page with no archive copy in the diff still publishes one tombstone; and (k) nothing for a nested path under `tasks_dir` that is neither a live top-level task page nor under `archive/`. — evidence: `go test ./pkg -run TestVaultApi -ginkgo.focus=Emitter -ginkgo.v` lists the named cases and asserts the event counts and identifiers; a real `git diff-tree` fixture (`pkg/changes_test.go`) moves a page into the archive and back through `GitDiffer` + `Emitter` and asserts 0 events for the move and 1 upsert for the move back. (Implemented on the branch in commit `2cc93a9`, prompt 010.)

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit` — lint, format, generate, tests, checks
- `go test ./pkg/... -run TestVaultApi -ginkgo.focus=Archive -ginkgo.v` — lists the archive cases
- `go test ./pkg/handler -run TestHandler -ginkgo.focus=Archive -ginkgo.v` — lists the archive handler cases
- `go test ./pkg -run TestVaultApi -ginkgo.focus="Emitter" -ginkgo.v` — lists the archive-move event cases and their event counts
- `go test ./pkg -run TestBuildPeakAllocation -count=1 -v` — existing peak bar still passes

### Operator-executable (runs on the host after PR merge / release)

- Release a new vault-api version and deploy it to dev; then run the throwaway-vault probe: create a vault with `25 Tasks/archive/2026/12/01/Beta.md`, start the new binary against it, and check `GET /api/v1/tasks/Beta` returns 200.

## Desired Behavior

1. **Archive table, not task rows.** After every full build and every changed-set refresh the index lists `<tasks_dir>/archive/YYYY/MM/DD/*.md` and stores one small entry per archived page: its `task_identifier` when present, the filename stem as title, its slug, its vault-relative path and its status. No body, no full task row, no goals/topics arrays are retained for an archived page. The table is keyed the same way live tasks are: `task_identifier`, title and slugified title. An archive folder that does not exist is a successful scan with zero entries; a scan that cannot read it leaves the table unavailable.
2. **Lookup order.** A task lookup resolves live rows first, then the archive table. An archived hit is served by reading the page from disk on demand; the returned item carries the archived path, the stored status, the title and the identifier. The single-task read returns 200 with the same document shape as a live page. Every id-addressed write resolves archived ids the same way.
3. **The list shows what is not finished, wherever it lives.** The task list returns every page in the live folder plus every archived page whose status is not terminal (`completed` / `aborted`), built on demand from the page on disk and carrying its real path under `archive/`; an archived non-terminal page appears in `items`, in `total` and through the filters (for example `status=in_progress`), so the scheduler and controller see it. Archived finished pages never appear in list results, `total` or the list cache, and for a vault whose archive holds only finished pages the list response is byte-identical to the same vault without them. The number of archived non-terminal pages is exposed as the gauge `vault_api_archive_nonterminal_pages{vault}`.
4. **Fail closed.** The archive table has three states: not loaded yet, ready (last scan succeeded), unavailable (last scan failed). While it is not ready, an id that is not among the live rows is answered with HTTP 503 and `{"error":"archive_index_unavailable"}` on reads, and a create or reopen that finds no live occupant is refused with HTTP 503 and no file write; it is never answered with 404 and never creates a page. Once ready, an unknown id answers 404 and a create proceeds.
5. **Bounded memory and prompt refresh.** 40,000 archived pages add at most 32 MiB to the retained index heap and keep the full rebuild inside the existing peak bar; the live task slice and the list path are untouched. A committed move live→archive or archive→live is reflected by the next changed-set refresh (no full rebuild), and the directory watch and fingerprint scans notice archive adds and removes.
6. **Warm start carries the archive table.** A snapshot exported by a built index carries the archive entries and the archive state; a warm start installs them with the live rows, publishes the two archive gauges, and accepts a snapshot only when its archive state is ready — a snapshot without a ready archive is rejected so the caller full-builds and scans the archive. A snapshot whose archive entries or refresh-seen pages name a path outside the exact archive shape is rejected.
7. **Unreadable archived pages are protected, never skipped silently.** An archived page whose frontmatter cannot be parsed or whose status is not a known value keeps an archive entry keyed by its filename title and slug, with an unknown status, is excluded from the list (its status is not a live row), and is counted in the index warnings and in the `vault_api_archive_unreadable_pages` gauge (labels: `vault`). A read by that title answers 422 `invalid_frontmatter` naming the archived path; a create or reopen with that title answers 409 `task_exists` naming the archived path; a create or reopen carrying a `task_identifier` whose bytes appear in an unreadable archived page's raw content answers 409 `task_exists` naming that page's path. A page whose identifier cannot be read is therefore protected by its filename title and slug and by the raw-byte identifier search across the unreadable archive pages.

8. **Change events on archive moves.** The pull-side emitter treats only live top-level `<tasks_dir>/*.md` pages as task paths: paths under `<tasks_dir>/archive/` and any other nested folder are skipped. A commit that moves a finished page into the archive (a delete of the live path plus an add of the archive path carrying the same identifier) publishes no event — the executor never spawns a terminal task, an upsert for the archive path would re-add a dead view entry, and a tombstone per moved page would flood the task topic. A tombstone for a deleted live path is suppressed when the same diff adds an archive page carrying that identifier; when the archive copy carries a different identifier the old identifier is tombstoned; when the archive copy cannot be parsed the tombstone is kept. A move back from the archive to the live folder publishes exactly one upsert for the live path (the archive delete publishes nothing), whether in one commit or split over two. Changes confined to `archive/` publish nothing.

## Constraints

- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile. The memory-footprint goal's merged functions stay intact.
- The lock projection stays intact: a task row is projected through the existing `taskItem` (which applies `LockEnabled` lock fields); archive entries hold no lock fields, and the lock routes (`pkg/handler/lock.go`, `resolveLockTask`) keep resolving live rows only and get no archive fallback.
- No new HTTP route and no new request parameter; the only new responses are the 503 `archive_index_unavailable` error body on the existing task routes, the 500 `read_failed` body on a disk read or parse failure after an index hit, and the existing 409 `task_exists` / 422 `invalid_frontmatter` bodies naming an archived path. Two new gauges: `vault_api_archive_unreadable_pages{vault}` and `vault_api_archive_nonterminal_pages{vault}`.
- No new configuration and no dependency on a new `vault-cli` release: vault-api scans `<tasks_dir>/archive/YYYY/MM/DD/` whenever the folder exists. `archive.enabled` and `archive.after_days` belong to vault-cli's cleanup command only.
- Archive layout matching is exact: `<tasks_dir>/archive/` followed by three numeric segments `YYYY/MM/DD`, then a safe base name ending `.md`. Anything else under `tasks_dir` is ignored.
- An archived page's status is read from its frontmatter. A page with unreadable frontmatter or an unknown status keeps a filename-keyed entry and counts in the warnings and the gauge; it is never dropped. A non-terminal archived page is indexed for lookup and listed.
- The derived snapshot layout key changes once for the archive fields (`SnapshotLayout`, computed from the persisted header and body types); pre-archive snapshots are discarded and rebuilt once.
- Recurring pages are never moved by the cleanup command (vault-cli skips a page with a non-empty `recurring:` key); vault-api treats any archived page by the same rules, with no recurring special case.
- Tests use throwaway vaults in a temp folder and a real git repository (or the existing git fixture helpers), never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega.
- `CHANGELOG.md` bullet under `## Unreleased` (the emitter fix bullet is already on the branch).

## Failure Modes

| Trigger | Expected behavior | Recovery |
|---|---|---|
| Archive folder unreadable or not scanned yet | Reads that miss live rows answer 503 `archive_index_unavailable`; creates refuse 503 with no write | Fix the directory or wait for the next successful scan; the next lookup succeeds |
| Unknown id with a ready archive | 404, create proceeds (today's behaviour) | None |
| Warm start from a snapshot whose archive state is not ready | Snapshot rejected; a full build scans the archive | None |
| Archive page has unparseable frontmatter or unknown status | Filename-keyed archive entry kept; excluded from the list; read answers 422 naming the path, create answers 409 naming the path, identifier bytes in the page answer 409; counted in warnings and `vault_api_archive_unreadable_pages` | Repair the page |
| Archived page has a non-terminal status | Listed like a live row with its archived path (gauge `vault_api_archive_nonterminal_pages` counts it) | None (write side in spec 004 heals it) |
| Create carrying an identifier that appears in an unreadable archived page | 409 `task_exists` naming the archived path; no file written | None |
| Full rebuild with 40,000 archived pages | Retained archive table within the 32 MiB bound, build peak within the existing bar | None |

## Security / Abuse

- **Attacker-controllable input:** the vault's markdown pages and the id/title in HTTP requests. The archive scan reads only regular `.md` files under `<tasks_dir>/archive/YYYY/MM/DD/` inside the vault root, with the existing containment checks; an id from a request never becomes a filesystem path without the same containment and safe-base-name rules live pages use.
- **Trust boundaries:** the archive is another folder of the same repository; no new network endpoint, no new credential.
- **What can hang or retry forever:** none — the archive scan is bounded directory reads on the existing refresh cadence; no new loop.
- **What must be validated:** the archive path shape (numeric date segments, safe base name), the status value, the restored snapshot's archive paths, and the live-vs-archive distinction on every lookup.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 (prompt 006) | Archive table + lookup + fail-closed state: scan `archive/YYYY/MM/DD/`, compact entries including filename-keyed unreadable entries + gauges, lookup fallback, `archive_index_unavailable` 503, list includes archived non-terminal pages only | 1, 2, 3, 4, 7 | 1, 2, 3 | — |
| 2 (prompt 007) | Changed-set, snapshot warm start, watch and fingerprint paths accept archive paths so a move refreshes without a rebuild and a warm start keeps the archive table | 5, 6 | 4, 5 | prompt 006 |
| 3 (prompt 010, completed) | Change events on archive moves — implemented by hand (`2cc93a9`), prompt 010 completed | 8 | 6 | — |
| 4 (spec 004) | Write side: reopen and write move-back, heal, race, two-clone merge — build 2 | — | — | spec 003 prompts |
| 5 (spec 004) | Memory and build-peak tests (40,000 archived pages), README, CHANGELOG — build 2 | — | — | spec 003 prompts |

Rationale: prompt 006 establishes the archive table and lookup contract prompt 007 wires into the refresh and warm-start paths; the write side, memory test and docs follow as spec 004 once this part is merged.

## Do-Nothing Option

Archived tasks disappear from vault-api: a lookup by identifier misses, `agent-task-controller` creates the same task again and runs a finished task a second time. The archive cleanup could not be switched on for any vault without that risk.
