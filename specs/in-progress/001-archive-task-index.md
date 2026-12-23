---
status: prompted
approved: "2026-12-23T21:10:26Z"
generating: "2026-12-23T21:32:37Z"
prompted: "2026-12-23T21:32:37Z"
branch: dark-factory/archive-task-index
---

## Summary

- Finished task pages move into a dated subfolder of the tasks folder (`<tasks_dir>/archive/YYYY/MM/DD/`), as designed in `[[Lock Inside the Task File and Archive for Finished Tasks]]` § 8. vault-api today reads only the top folder, so an archived task disappears from its index.
- With a finished task missing from the index, a lookup by identifier misses and a create or reopen for the same task writes a second file and runs the finished task again. That is the main risk this change closes.
- vault-api keeps a small archive lookup table — identifier, title, slug, path and status per archived page — and reads the page from disk when asked; archived pages are never held as full task rows.
- A lookup by identifier, filename or slug resolves an archived page; any write that reaches an archived task, including a reopen, moves the page back into the live folder first.
- The task list excludes archived finished pages; an archived page that is not finished stays listed like a live row with its real path, so the scheduler sees it and the first write moves it back.
- Until the archive scan has succeeded, a lookup that misses the live rows fails closed instead of answering "not found".

## Problem

The archive job (`bborbe/vault-cli`) moves a task page from `<tasks_dir>/<name>.md` into `<tasks_dir>/archive/YYYY/MM/DD/<name>.md` once it has been completed or aborted for longer than `after_days`, with no live lock and its goal finished.

vault-api does not see those pages: it lists the tasks folder one level deep, its changed-set path mapper drops any name containing `/`, and its directory fingerprint, page-state watch and stability scans read the top folder only.

The visible failure is not a 404 in a listing: `agent-task-controller` resolves a task by identifier through the single-task read and, on a miss, creates the page. The duplicate-identifier guard on create also asks the index, which misses an archived page, so the same finished task is created a second time and runs again.

## Goal

vault-api answers for archived task pages without holding them in memory like live pages:

- a lookup by `task_identifier`, filename title or slug resolves an archived page and the single-task read returns its document, with its path under `<tasks_dir>/archive/YYYY/MM/DD/`;
- a create or reopen that would duplicate an archived page is refused, and a reopen moves the page back into the live folder before rewriting it, leaving exactly one file;
- an archive move and a reopen racing each other end with exactly one copy;
- while the archive has not been scanned successfully, a lookup that misses the live rows answers 503, never 404;
- 40,000 archived finished pages cost a bounded, small amount of memory, and the live list response is unchanged; an archived page that is not finished appears in the list with its archived path until its first write heals it.

## Non-goals

- The lock fields and lock endpoints (`lock_id`, `lock_valid_until`, lock commits) — a sibling task.
- Moving pages into the archive: that is `bborbe/vault-cli`'s cleanup command. vault-api only reads archived pages and moves one back on reopen.
- Changing the task list shape or filters: archived finished pages stay excluded; an archived page that is not finished is listed as a row with its real path (the scheduler must see it), with the same filters, cache and response shape.
- Seibert vaults, or switching archiving on for any vault.
- The git-rest write path beyond the delete call the move-back needs.
- Goals, topics, objectives, decisions and daily notes — only task pages are archived.

## Acceptance Criteria

- [ ] **Archived pages resolve on the read surface and stay out of the list.** In a throwaway vault with one live page `Alpha.md` and one archived page `25 Tasks/archive/2026/12/01/Beta.md` (status `completed`, `task_identifier: 11111111-2222-3333-4444-555555555555`), HTTP requests through the service router: `GET /api/v1/tasks/11111111-2222-3333-4444-555555555555`, `GET /api/v1/tasks/Beta` and `GET /api/v1/tasks/beta` each return 200 with `id` `11111111-2222-3333-4444-555555555555` and `title` `Beta`; `GET /api/v1/tasks` (no filter) and `GET /api/v1/tasks?status=completed` return `Alpha` only, their `total` counts live rows only, and the response body does not contain `Beta`; the list body is byte-identical to the same vault without the archive folder. With a second archived page `25 Tasks/archive/2026/12/01/Delta.md` whose status is `in_progress`, `GET /api/v1/tasks` and `GET /api/v1/tasks?status=in_progress` contain `Delta` with `path` `25 Tasks/archive/2026/12/01/Delta.md` and `total` counts it, and the `vault_api_archive_nonterminal_pages{vault}` gauge reads 1. The test fails if the archive lookup is removed (the three reads then return 404), if archived finished rows are added to the list (the body then contains `Beta`), or if the non-terminal archived page is left out of the list. — evidence: `go test ./pkg/... -run TestSuite -ginkgo.focus=Archive -ginkgo.v` reports ≥ 1 spec passed and lists the named case; the test asserts the three 200 answers, the body assertions and the gauge reading.
- [ ] **A lookup fails closed until the archive scan succeeded.** Two triggers, both uid-independent: (a) `25 Tasks/archive` is a regular file instead of a directory, so the scan fails for any user; (b) a fresh index whose archive scan has not run yet. With either, `GET /api/v1/tasks/unknown-id` returns 503 with `{"error":"archive_index_unavailable"}` and `POST /api/v1/tasks` with a new title and identifier returns 503 and writes no file (`git status --porcelain` in the fixture is empty). With `25 Tasks/archive` removed (no archive folder at all) the archive is ready-and-empty: an unknown id returns 404 and the create returns 201. — evidence: the same `go test` invocation lists the named case and the test logs the observed status codes and the `git status` line (empty) it asserted, so `-ginkgo.v` output shows `503`, `404` and `201` and the empty status line.
- [ ] **Reopen moves an archived page back before rewriting it, and a plain create refuses.** On the fixture above, `POST /api/v1/tasks` with `{"title":"Beta","reopen":"terminal","frontmatter":{"status":"in_progress","phase":"execution"},"body":"reopened"}` returns 200 with `reopened: true`; `25 Tasks/Beta.md` exists with the new body; `25 Tasks/archive/2026/12/01/Beta.md` does not exist; `find <vault> -name 'Beta.md'` prints exactly one line, the live path. Without `reopen` the same POST returns 409 `task_exists` naming the archived path and writes nothing. A `PATCH /api/v1/tasks/{id}`, `PUT …/content`, `PATCH …/status` and `POST …/approve` on an archived task also leave exactly one file, the live path, and the response names the live path. The test fails if the move-back step is removed (then the archive file remains). — evidence: the same `go test` invocation lists the named cases and the test logs the `find` count (`1`), the live path and the absent archive path it asserted, so `-ginkgo.v` output shows them.
- [ ] **A concurrent archive move and reopen leaves exactly one copy.** A test named `TestArchiveMoveRacesReopenLeavesOneCopy` (or a Ginkgo spec whose full text is `a concurrent archive move and reopen leaves exactly one copy`) drives both interleavings on a real git fixture: (a) the move commits first and vault-api's index is stale — the reopen writes the live page, finds the archive copy by asking git-rest for the archive path (a tree read, not the index) and deletes it; (b) the reopen commits first — the move is refused or re-checked and skipped because the page is no longer terminal. After each interleaving `find <vault> -path '*<name>.md'` prints exactly one line and it is the live path with the reopened content; the test runs under `-race`. — evidence: `go test -race ./pkg/... -run TestArchiveMoveRacesReopen -count=1 -v` passes and prints the interleaving names.
- [ ] **A reopen that landed in the archive is healed to the live folder.** Two clones of one vault and a real merge: clone A commits the cleanup move `25 Tasks/Delta.md` → `25 Tasks/archive/2026/12/01/Delta.md`; clone B, on the old head, reopens `Delta` (status `in_progress`) and pushes, and the merge carries B's edit into the archive copy, so the page exists only at the archive path with a non-terminal status. A test named `TestArchivedReopenFromAnotherClusterIsHealed` (or a Ginkgo spec whose full text is `a page whose reopen landed in the archive is healed to the live folder`) then drives vault-api against that vault: before any write, `GET /api/v1/tasks?status=in_progress` contains `Delta` with its archived path and `vault_api_archive_nonterminal_pages{vault}` reads 1, and `GET /api/v1/tasks/Delta` returns 200 with the reopened content; a `PATCH /api/v1/tasks/Delta` (or `POST /api/v1/tasks` with `reopen: "terminal"`) moves the page back; afterwards `find <vault> -name 'Delta.md'` prints exactly one line, the live path with the reopened content, the archive path is gone, the gauge reads 0, and a second write on the task succeeds. — evidence: the same `go test` invocation lists the named case and the test logs the `find` count (`1`), the live path and the gauge readings it asserted.
- [ ] **Unreadable archived pages are protected, never skipped silently.** An archived page `25 Tasks/archive/2026/12/01/Broken.md` with malformed frontmatter and an archived page `Odd.md` with an unknown status each keep an entry keyed by filename: `GET /api/v1/tasks/Broken` returns 422 `invalid_frontmatter` naming the archived path (never 404), `POST /api/v1/tasks` with title `Broken` returns 409 `task_exists` naming the archived path and writes nothing, `POST /api/v1/tasks` with a `task_identifier` whose bytes appear in `Broken.md` returns 409 naming the archived path, and the archive unreadable count is 2 in the index warnings and in the `vault_api_archive_unreadable_pages` gauge. — evidence: the same `go test` invocation lists the named case and the test logs the status codes and the count it asserted.
- [ ] **40,000 archived pages stay within the memory bound.** A test named `TestArchiveIndexMemory` builds a fixture with 40,000 archived pages (small frontmatter pages under `25 Tasks/archive/2026/12/01/`) and 2,000 live pages of ~15 KB: the retained heap delta after `Build` and `runtime.GC()`, read from `/memory/classes/heap/objects:bytes` (the measured value, never a constant), against the same fixture without archived pages is ≤ 32 MiB; the full-build peak live heap is within the existing `TestBuildPeakAllocation` bar (`buildPeakBaselineBytes` × 60%); `QueryTasks` returns exactly the 2,000 live rows and `GET /api/v1/tasks` does not contain any archived page title; the list response is byte-identical with and without the archive pages. The test fails if archived pages are held in the live task slice (the row count and retained delta assertions fail). — evidence: `go test ./pkg -run TestArchiveIndexMemory -count=1 -v` prints the measured retained delta, build peak and row count and passes.
- [ ] **A move into or out of the archive is seen without a full rebuild.** A commit that deletes `25 Tasks/Gamma.md` and adds `25 Tasks/archive/2026/12/01/Gamma.md` is accepted by the changed-set path mapper (`<dir>/archive/YYYY/MM/DD/<name>.md` maps to a task change); after one refresh tick the list no longer carries `Gamma` and `GET /api/v1/tasks/Gamma` still returns 200. The reverse commit puts the live row back. A path under `tasks_dir` that is not an exact `archive/YYYY/MM/DD/<name>.md` page (e.g. `archive/notes.md`, `archive/2026/12/01/deeper/x.md`) is ignored and changes no row. — evidence: the same `go test` invocation lists the named cases and asserts the row set before and after each tick.
- [ ] **No archive folder means no behaviour change, and the repo gates pass.** On a fixture with no `archive/` folder the index rows, `QueryTasks` result and list responses are unchanged; `make precommit` exits 0; `CHANGELOG.md` carries a bullet under `## Unreleased`; `README.md` carries the literal phrase `archived task pages` in a section stating they resolve by identifier and slug, are excluded from the list, and answer 503 `archive_index_unavailable` until the archive scan succeeds. — evidence: `make precommit` exit code 0; `awk '/^## /{sec=$0} /archiv/{print sec}' CHANGELOG.md` prints `## Unreleased`; `grep -c 'archived task pages' README.md` and `grep -c 'archive_index_unavailable' README.md` print ≥ 1 each.

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit` — lint, format, generate, tests, checks
- `go test ./pkg/... -run TestSuite -ginkgo.focus=Archive -ginkgo.v` — lists the archive cases
- `go test -race ./pkg/... -run TestArchiveMoveRacesReopen -count=1 -v`
- `go test ./pkg/... -run TestArchivedReopenFromAnotherClusterIsHealed -count=1 -v`
- `go test ./pkg -run TestArchiveIndexMemory -count=1 -v`
- `go test ./pkg -run TestBuildPeakAllocation -count=1 -v` — existing peak bar still passes
- `awk '/^## /{sec=$0} /archiv/{print sec}' CHANGELOG.md` — prints `## Unreleased`

### Operator-executable (runs on the host after PR merge / release)

- Release a new vault-api version and deploy it to dev; then run the throwaway-vault probe: create a vault with `25 Tasks/archive/2026/12/01/Beta.md`, start the new binary against it, and check `GET /api/v1/tasks/Beta` returns 200 and `POST /api/v1/tasks` with `reopen: "terminal"` moves the file back to `25 Tasks/Beta.md`.

## Desired Behavior

1. **Archive table, not task rows.** After every full build and every changed-set refresh the index lists `<tasks_dir>/archive/YYYY/MM/DD/*.md` and stores one small entry per archived page: its `task_identifier` when present, the filename stem as title, its slug, its vault-relative path and its status. No body, no full task row, no goals/topics arrays are retained for an archived page. The table is keyed the same way live tasks are: `task_identifier`, title and slugified title. An archive folder that does not exist is a successful scan with zero entries; a scan that cannot read it leaves the table unavailable.
2. **Lookup order.** A task lookup resolves live rows first, then the archive table. An archived hit is served by reading the page from disk on demand; the returned item carries the archived path, the stored status, the title and the identifier. The single-task read returns 200 with the same document shape as a live page. Every id-addressed write resolves archived ids the same way.
3. **The list shows what is not finished, wherever it lives.** The task list returns every page in the live folder plus every archived page whose status is not terminal (`completed` / `aborted`), built on demand from the page on disk and carrying its real path under `archive/`; an archived non-terminal page appears in `items`, in `total` and through the filters (for example `status=in_progress`), so the scheduler and controller see it and the first write heals it. Archived finished pages never appear in list results, `total` or the list cache, and for a vault whose archive holds only finished pages the list response is byte-identical to the same vault without them. The number of archived non-terminal pages is exposed as the gauge `vault_api_archive_nonterminal_pages{vault}`.
4. **Fail closed.** The archive table has three states: not loaded yet, ready (last scan succeeded), unavailable (last scan failed). While it is not ready, an id that is not among the live rows is answered with HTTP 503 and `{"error":"archive_index_unavailable"}` on reads, and a create or reopen that finds no live occupant is refused with HTTP 503 and no file write; it is never answered with 404 and never creates a page. Once ready, an unknown id answers 404 and a create proceeds.
5. **Create and reopen against an archive occupant.** A `POST /api/v1/tasks` whose live path is free checks the archive table for the same identifier, title or slug. A match without `reopen: "terminal"` is refused with 409 `task_exists` naming the archived path and identifier, and no file is written. With `reopen: "terminal"` and a terminal archived match, the live page is written first (reopened content at `<tasks_dir>/<title>.md`), then the archived file is deleted; the response is 200 with `reopened: true`. A non-terminal archived match is healed back to the live folder (point 6) and then answered 409 `task_exists` naming the now-live path and its non-terminal status, so the task is live and workable and is never refused for ever. An unreadable archived match follows point 9. No match creates a new page as today.
6. **Any write moves an archived page back first — a non-terminal archived page is healed.** A `PATCH`, `PUT …/content`, status or phase move, approve, readdress, field delete or answer that reaches an archived task moves the page back to `<tasks_dir>/<title>.md` (write live, delete archive) before applying the write, so no write ever lands in `archive/`; a non-terminal archived page — for example a reopen whose edit a merge put into the archive copy from another cluster — is therefore healed by the first write or reopen that reaches it, and a `GET` resolves and serves it (200) while it is archived. The index drops the archive entry and upserts the live row. A move-back is exactly two git-rest calls: `POST /api/v1/files/<live path>` (write) then `DELETE /api/v1/files/<archive path>` (delete). Between the two commits a reader sees both files: the live copy holds the new content and wins every lookup (live rows resolve first); the second call removes the archive copy. If the write succeeds and the delete fails, the response is HTTP 500 with `{"error":"archive_move_failed","archived_path":"<path>"}` and the next write attempt deletes the leftover archive copy.
7. **Exactly one copy after a race.** When the cleanup runner's move commit and a reopen of the same page race, the end state is one file at the live path with the reopened content and no file in `archive/`. If the move commits first while vault-api's index is stale, the reopen still finds the archive copy after writing the live page by asking git-rest for files matching `<tasks_dir>/archive/*/*/*/<title>.md` (a tree read, never the index) and deletes every match; if the reopen commits first, the cleanup runner's guarded push is rejected or re-checked and it skips the now non-terminal page. After any successful reopen response, exactly one file exists for that page name under `tasks_dir`.
8. **Bounded memory and prompt refresh.** 40,000 archived pages add at most 32 MiB to the retained index heap and keep the full rebuild inside the existing peak bar; the live task slice and the list path are untouched. A committed move live→archive or archive→live is reflected by the next changed-set refresh (no full rebuild), and the directory watch and fingerprint scans notice archive adds and removes.
9. **Unreadable archived pages are protected, never skipped silently.** An archived page whose frontmatter cannot be parsed or whose status is not a known value keeps an archive entry keyed by its filename title and slug, with an unknown status, is excluded from the list (its status is not a live row), and is counted in the index warnings and in the `vault_api_archive_unreadable_pages` gauge (labels: `vault`). A read by that title answers 422 `invalid_frontmatter` naming the archived path; a create or reopen with that title answers 409 `task_exists` naming the archived path; a create or reopen carrying a `task_identifier` whose bytes appear in an unreadable archived page's raw content answers 409 `task_exists` naming that page's path. A page whose identifier cannot be read is therefore protected by its filename title and slug and by the raw-byte identifier search across the unreadable archive pages.

## Constraints

- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile. The memory-footprint goal's merged functions stay intact.
- No new HTTP route and no new request parameter; the only new responses are the 503 `archive_index_unavailable` error body on the existing task routes, the 500 `archive_move_failed` body on a failed move-back delete, and the existing 409 `task_exists` / 422 `invalid_frontmatter` bodies naming an archived path. Two new gauges: `vault_api_archive_unreadable_pages{vault}` and `vault_api_archive_nonterminal_pages{vault}`.
- No new configuration and no dependency on a new `vault-cli` release: vault-api scans `<tasks_dir>/archive/YYYY/MM/DD/` whenever the folder exists. `archive.enabled` and `archive.after_days` belong to vault-cli's cleanup command only.
- Archive layout matching is exact: `<tasks_dir>/archive/` followed by three numeric segments `YYYY/MM/DD`, then a safe base name ending `.md`. Anything else under `tasks_dir` is ignored.
- The git-rest client can delete a file at a vault-relative path through `DELETE /api/v1/files/{path}` (the existing git-rest delete route); the write call stays. Both calls use the existing gateway secret and initiator header.
- An archived page's status is read from its frontmatter. A page with unreadable frontmatter or an unknown status keeps a filename-keyed entry and counts in the warnings and the gauge; it is never dropped. A non-terminal archived page is indexed for lookup and healed back to the live folder by the first write or reopen that reaches it.
- Recurring pages are never moved by the cleanup command (vault-cli skips a page with a non-empty `recurring:` key); vault-api treats any archived page by the same rules, with no recurring special case.
- A move-back is exactly two git-rest calls (write live, delete archive); the write comes first so a failure never loses the page. Between them both files exist and the live copy wins lookups.
- Lock fields (`lock_*`) are neither read nor written here.
- Tests use throwaway vaults in a temp folder and a real git repository (or the existing git fixture helpers), never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega.
- `CHANGELOG.md` bullet under `## Unreleased`; `README.md` documents the archived-page lookup, the list exclusion and the fail-closed 503.

## Failure Modes

| Trigger | Expected behavior | Recovery |
|---|---|---|
| Archive folder unreadable or not scanned yet | Reads that miss live rows answer 503 `archive_index_unavailable`; creates refuse 503 with no write | Fix the directory or wait for the next successful scan; the next lookup succeeds |
| Unknown id with a ready archive | 404, create proceeds (today's behaviour) | None |
| Create for an archived page without `reopen: "terminal"` | 409 `task_exists` naming the archived path; no file written | Caller sends `reopen: "terminal"` if it means to reopen |
| Reopen of an archived terminal page | Live page written with the reopened content, archive file deleted, 200 `reopened: true` | None |
| Reopen of a non-terminal archived page (another cluster's reopen merged into the archive copy) | Page healed back to the live folder, then 409 `task_exists` naming the live path and its non-terminal status; the task is live and workable | None |
| Write (PATCH/status/approve/…) to an archived task | Page moved back to the live folder first, then written | None |
| Write live succeeds, delete archive fails | 500 `archive_move_failed` naming the archived path; the next write deletes the leftover archive copy | Retry the write; the leftover is removed by the next write or reopen |
| git-rest unavailable during the move-back | The write fails before any file changes; the task stays archived | Retry when git-rest answers |
| Cleanup move and reopen race | Exactly one live copy; loser re-checks and skips or retries; the reopen finds the archive copy through git-rest, not the index | None |
| Archive page has unparseable frontmatter or unknown status | Filename-keyed archive entry kept; excluded from the list; read answers 422 naming the path, create answers 409 naming the path, identifier bytes in the page answer 409; counted in warnings and `vault_api_archive_unreadable_pages` | Repair the page |
| Archived page has a non-terminal status | Listed like a live row with its archived path (gauge `vault_api_archive_nonterminal_pages` counts it); the first write or reopen heals it back to the live folder | None |
| Create carrying an identifier that appears in an unreadable archived page | 409 `task_exists` naming the archived path; no file written | None |
| Full rebuild with 40,000 archived pages | Retained archive table ≤ 32 MiB, build peak within the existing bar | None |

## Security / Abuse

- **Attacker-controllable input:** the vault's markdown pages and the id/title in HTTP requests. The archive scan reads only regular `.md` files under `<tasks_dir>/archive/YYYY/MM/DD/` inside the vault root, with the existing containment checks; an id from a request never becomes a filesystem path without the same containment and safe-base-name rules live pages use.
- **Trust boundaries:** the archive is another folder of the same repository; no new network endpoint, no new credential. The delete call to git-rest uses the same gateway secret and initiator header as `WriteFile`.
- **What can hang or retry forever:** none — the archive scan is bounded directory reads on the existing refresh cadence; no new loop.
- **What must be validated:** the archive path shape (numeric date segments, safe base name), the status value, and the live-vs-archive distinction on every write so a write cannot land in `archive/` or create a duplicate page.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Archive table + lookup + fail-closed state: scan `archive/YYYY/MM/DD/`, compact entries including filename-keyed unreadable entries + gauges, lookup fallback, `archive_index_unavailable` 503, list includes archived non-terminal pages only | 1, 2, 3, 4, 9 | 1, 2, 6, 9 | — |
| 2 | Changed-set, snapshot, watch and fingerprint paths accept archive paths so a move refreshes without a rebuild | 8 | 8 | prompt 1 |
| 3 | Reopen and write move-back: archive occupant checks on create, `DeleteFile` on the git-rest client, move-back/heal before any write, stale-index archive find via git-rest, race and two-clone merge tests | 5, 6, 7 | 3, 4, 5 | prompt 1 |
| 4 | Memory and build-peak tests (40,000 archived pages), README, `## Unreleased` CHANGELOG bullet | 8 | 7, 9 | prompts 1, 2 |

Rationale: prompt 1 establishes the archive table and lookup contract every later prompt reads; prompt 2 wires the refresh/watch paths to the same table; prompt 3 adds the write side (reopen, move-back, heal, race); prompt 4 adds the measurement and docs.

## Do-Nothing Option

Archived tasks disappear from vault-api: a lookup by identifier misses, `agent-task-controller` creates the same task again and runs a finished task a second time, and a reopen writes a second file beside the archived one. The archive cleanup could not be switched on for any vault without that risk.
