---
status: completed
approved: "2026-12-23T21:10:26Z"
generating: "2026-12-25T07:56:40Z"
prompted: "2026-12-25T08:27:17Z"
verifying: "2026-12-25T08:46:29Z"
completed: "2026-12-25T08:51:42Z"
branch: dark-factory/archive-task-writes
task: 0f442755-31cc-5a31-a46b-329a129c5272
---

## Summary

- Part 2 of the archive work (part 1 is `specs/completed/003-archive-task-index.md`): the write side, the memory bound and the docs.
- A create or reopen that would duplicate an archived page is refused, and a reopen moves the page back into the live folder before rewriting it, leaving exactly one file.
- Any write that reaches an archived task moves the page back to the live folder first; a non-terminal archived page is healed by its first write.
- An archive move and a reopen racing each other end with exactly one copy.
- 40,000 archived finished pages stay within a bounded, small amount of memory and inside the existing build-peak bar.
- README and CHANGELOG document the archived-page behaviour.

## Problem

After part 1 an archived page resolves on reads and fails closed until scanned, but the write surface still assumes every task lives in the live folder: a create for an archived identifier or title would write a second file, a reopen would leave the archived copy beside the new live page, and a write to an archived task would target the archive path. The archive cleanup could not be switched on for any vault without that risk.

## Goal

- a create or reopen that would duplicate an archived page is refused, and a reopen moves the page back into the live folder before rewriting it, leaving exactly one file;
- a write that reaches an archived task moves the page back first, and an archived page that is not finished is healed back to the live folder;
- an archive move and a reopen racing each other end with exactly one copy;
- 40,000 archived finished pages cost a bounded, small amount of memory, and the live list response is unchanged;
- README and CHANGELOG state how archived pages resolve, the list exclusion and the fail-closed 503.

## Non-goals

- The read side (archive table, lookup, fail-closed state, list visibility, refresh, warm start, emitter): `specs/completed/003-archive-task-index.md`.
- The lock fields and lock routes: archive entries hold no lock fields; lock routes keep resolving live rows only.
- Moving pages into the archive: `bborbe/vault-cli`'s cleanup command.
- Seibert vaults, or switching archiving on for any vault.
- Goals, topics, objectives, decisions and daily notes — only task pages are archived.

## Acceptance Criteria

- [ ] **Reopen moves an archived page back before rewriting it, and a plain create refuses.** On a fixture with live `25 Tasks/Alpha.md` and archived `25 Tasks/archive/2026/12/01/Beta.md` (status `completed`, identifier `11111111-2222-3333-4444-555555555555`), `POST /api/v1/tasks` with `{"title":"Beta","reopen":"terminal","frontmatter":{"status":"in_progress","phase":"execution"},"body":"reopened"}` returns 200 with `reopened: true`; `25 Tasks/Beta.md` exists with the new body; `25 Tasks/archive/2026/12/01/Beta.md` does not exist; `find <vault> -name 'Beta.md'` prints exactly one line, the live path. Without `reopen` the same POST returns 409 `task_exists` naming the archived path and writes nothing. A `PATCH /api/v1/tasks/{id}`, `PUT …/content`, `PATCH …/status` and `POST …/approve` on an archived task also leave exactly one file, the live path, and the response names the live path. The test fails if the move-back step is removed (then the archive file remains). — evidence: the same `go test` invocation lists the named cases and the test logs the `find` count (`1`), the live path and the absent archive path it asserted, so `-ginkgo.v` output shows them.
- [ ] **A concurrent archive move and reopen leaves exactly one copy.** A test named `TestArchiveMoveRacesReopenLeavesOneCopy` (or a Ginkgo spec whose full text is `a concurrent archive move and reopen leaves exactly one copy`) drives both interleavings on a real git fixture: (a) the move commits first and vault-api's index is stale — the reopen writes the live page, finds the archive copy by asking git-rest for the archive path (a tree read, not the index) and deletes it; (b) the reopen commits first — the move is refused or re-checked and skipped because the page is no longer terminal. After each interleaving `find <vault> -path '*<name>.md'` prints exactly one line and it is the live path with the reopened content; the test runs under `-race`. — evidence: `go test -race ./pkg/... -run TestArchiveMoveRacesReopen -count=1 -v` passes and prints the interleaving names.
- [ ] **A reopen that landed in the archive is healed to the live folder.** Two clones of one vault and a real merge: clone A commits the cleanup move `25 Tasks/Delta.md` → `25 Tasks/archive/2026/12/01/Delta.md`; clone B, on the old head, reopens `Delta` (status `in_progress`) and pushes, and the merge carries B's edit into the archive copy, so the page exists only at the archive path with a non-terminal status. A test named `TestArchivedReopenFromAnotherClusterIsHealed` (or a Ginkgo spec whose full text is `a page whose reopen landed in the archive is healed to the live folder`) then drives vault-api against that vault: before any write, `GET /api/v1/tasks?status=in_progress` contains `Delta` with its archived path and `vault_api_archive_nonterminal_pages{vault}` reads 1, and `GET /api/v1/tasks/Delta` returns 200 with the reopened content; a `PATCH /api/v1/tasks/Delta` (or `POST /api/v1/tasks` with `reopen: "terminal"`) moves the page back; afterwards `find <vault> -name 'Delta.md'` prints exactly one line, the live path with the reopened content, the archive path is gone, the gauge reads 0, and a second write on the task succeeds. — evidence: the same `go test` invocation lists the named case and the test logs the `find` count (`1`), the live path and the gauge readings it asserted.
- [ ] **40,000 archived pages stay within the memory bound.** A test named `TestArchiveIndexMemory` builds a fixture with 40,000 archived pages (small frontmatter pages under `25 Tasks/archive/2026/12/01/`) and 2,000 live pages of ~15 KB: the retained heap delta after `Build` and `runtime.GC()`, read from `/memory/classes/heap/objects:bytes` (the measured value, never a constant), against the same fixture without archived pages is ≤ 32 MiB; the full-build peak live heap is within the existing `TestBuildPeakAllocation` bar (`buildPeakBaselineBytes` × 60%); `QueryTasks` returns exactly the 2,000 live rows and `GET /api/v1/tasks` does not contain any archived page title; the list response is byte-identical with and without the archive pages. The test fails if archived pages are held in the live task slice (the row count and retained delta assertions fail). — evidence: `go test ./pkg -run TestArchiveIndexMemory -count=1 -v` prints the measured retained delta, build peak and row count and passes.
- [ ] **No archive folder means no behaviour change, and the repo gates pass.** On a fixture with no `archive/` folder the index rows, `QueryTasks` result and list responses are unchanged; `make precommit` exits 0; `CHANGELOG.md` carries a bullet under `## Unreleased`; `README.md` carries the literal phrase `archived task pages` in a section stating they resolve by identifier and slug, are excluded from the list, and answer 503 `archive_index_unavailable` until the archive scan succeeds. — evidence: `make precommit` exit code 0; `awk '/^## /{sec=$0} /archiv/{print sec}' CHANGELOG.md` prints `## Unreleased`; `grep -c 'archived task pages' README.md` and `grep -c 'archive_index_unavailable' README.md` print ≥ 1 each.

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit` — lint, format, generate, tests, checks
- `go test -race ./pkg/... -run TestArchiveMoveRacesReopen -count=1 -v`
- `go test ./pkg/... -run TestArchivedReopenFromAnotherClusterIsHealed -count=1 -v`
- `go test ./pkg -run TestArchiveIndexMemory -count=1 -v`
- `go test ./pkg -run TestBuildPeakAllocation -count=1 -v` — existing peak bar still passes
- `awk '/^## /{sec=$0} /archiv/{print sec}' CHANGELOG.md` — prints `## Unreleased`

### Operator-executable (runs on the host after PR merge / release)

- Release a new vault-api version and deploy it to dev; then run the throwaway-vault probe: create a vault with `25 Tasks/archive/2026/12/01/Beta.md`, start the new binary against it, and check `POST /api/v1/tasks` with `reopen: "terminal"` moves the file back to `25 Tasks/Beta.md`.

## Desired Behavior

1. **Create and reopen against an archive occupant.** A `POST /api/v1/tasks` whose live path is free checks the archive table for the same identifier, title or slug. A match without `reopen: "terminal"` is refused with 409 `task_exists` naming the archived path and identifier, and no file is written. With `reopen: "terminal"` and a terminal archived match, the live page is written first (reopened content at `<tasks_dir>/<title>.md`), then the archived file is deleted; the response is 200 with `reopened: true`. A non-terminal archived match is healed back to the live folder (point 2) and then answered 409 `task_exists` naming the now-live path and its non-terminal status, so the task is live and workable and is never refused for ever. An unreadable archived match follows part 1 point 7. A re-address to a name that matches an archived entry is refused with 409 naming the archived path. No match creates a new page as today.
2. **Any write moves an archived page back first — a non-terminal archived page is healed.** A `PATCH`, `PUT …/content`, status or phase move, approve, readdress, field delete or answer that reaches an archived task moves the page back to `<tasks_dir>/<title>.md` (write live, delete archive) before applying the write, so no write ever lands in `archive/`; a non-terminal archived page — for example a reopen whose edit a merge put into the archive copy from another cluster — is therefore healed by the first write or reopen that reaches it, and a `GET` resolves and serves it (200) while it is archived. The index drops the archive entry and upserts the live row. A move-back is exactly two git-rest calls: `POST /api/v1/files/<live path>` (write) then `DELETE /api/v1/files/<archive path>` (delete). Between the two commits a reader sees both files: the live copy holds the new content and wins every lookup (live rows resolve first); the second call removes the archive copy. If the write succeeds and the delete fails, the response is HTTP 500 with `{"error":"archive_move_failed","archived_path":"<path>"}` and the next write attempt deletes the leftover archive copy.
3. **Exactly one copy after a race.** When the cleanup runner's move commit and a reopen of the same page race, the end state is one file at the live path with the reopened content and no file in `archive/`. If the move commits first while vault-api's index is stale, the reopen still finds the archive copy after writing the live page by asking git-rest for files matching `<tasks_dir>/archive/*/*/*/<title>.md` (a tree read, never the index) and deletes every match; if the reopen commits first, the cleanup runner's guarded push is rejected or re-checked and it skips the now non-terminal page. After any successful reopen response, exactly one file exists for that page name under `tasks_dir`.
4. **A live lock blocks the move, also when it is taken after the snapshot.** A task whose page was moved is no longer listed in vault-api's live lock list and cannot be locked, so the cleanup runner must skip a page carrying a live lock (`lock_id` with a missing/unparseable `lock_valid_until` or one within 2 minutes of now) and must re-check the lock immediately before the move commit: a lock taken after the runner's snapshot changes the page on the remote, the guarded fast-forward push is rejected, the runner refetches and re-evaluates the page, sees the live lock and leaves the page live. A lock taken after the push has landed on a page that is already archived is not possible on the live path (git-rest refuses the lock), so no live lock is ever lost. Tests: a page whose lock is committed between the snapshot and the push stays live and the run does not move it.
5. **Bounded memory.** 40,000 archived pages add at most 32 MiB to the retained index heap and keep the full rebuild inside the existing peak bar; the live task slice and the list path are untouched.

## Constraints

- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile. The memory-footprint goal's merged functions stay intact.
- The lock projection stays intact: a task row is projected through the existing `taskItem` (which applies `LockEnabled` lock fields); archive entries hold no lock fields, and the lock routes (`pkg/handler/lock.go`) keep resolving live rows only.
- No new HTTP route and no new request parameter; the only new responses are the 500 `archive_move_failed` body on a failed move-back delete and the existing 409 `task_exists` / 422 `invalid_frontmatter` bodies naming an archived path. Two gauges exist from part 1: `vault_api_archive_unreadable_pages{vault}` and `vault_api_archive_nonterminal_pages{vault}`.
- No new configuration and no dependency on a new `vault-cli` release.
- Archive layout matching is exact: `<tasks_dir>/archive/` followed by three numeric segments `YYYY/MM/DD`, then a safe base name ending `.md`. Anything else under `tasks_dir` is ignored.
- The git-rest client can delete a file at a vault-relative path through `DELETE /api/v1/files/{path}` and list files through `GET /api/v1/files/?glob=`; both use the existing gateway secret and initiator header.
- A move-back is exactly two git-rest calls (write live, delete archive); the write comes first so a failure never loses the page. Between them both files exist and the live copy wins lookups.
- Tests use throwaway vaults in a temp folder and a real git repository (or the existing git fixture helpers), never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega.
- `CHANGELOG.md` bullet under `## Unreleased`; `README.md` documents the archived-page lookup, the list exclusion and the fail-closed 503.

## Failure Modes

| Trigger | Expected behavior | Recovery |
|---|---|---|
| Create for an archived page without `reopen: "terminal"` | 409 `task_exists` naming the archived path; no file written | Caller sends `reopen: "terminal"` if it means to reopen |
| Reopen of an archived terminal page | Live page written with the reopened content, archive file deleted, 200 `reopened: true` | None |
| Reopen of a non-terminal archived page (another cluster's reopen merged into the archive copy) | Page healed back to the live folder, then 409 `task_exists` naming the live path and its non-terminal status; the task is live and workable | None |
| Write (PATCH/status/approve/…) to an archived task | Page moved back to the live folder first, then written | None |
| Write live succeeds, delete archive fails | 500 `archive_move_failed` naming the archived path; the next write deletes the leftover archive copy | Retry the write; the leftover is removed by the next write or reopen |
| git-rest unavailable during the move-back | The write fails before any file changes; the task stays archived | Retry when git-rest answers |
| Cleanup move and reopen race | Exactly one live copy; loser re-checks and skips or retries; the reopen finds the archive copy through git-rest, not the index | None |
| Full rebuild with 40,000 archived pages | Retained archive table ≤ 32 MiB, build peak within the existing bar | None |

## Security / Abuse

- **Attacker-controllable input:** the vault's markdown pages and the id/title in HTTP requests. The archive scan and the stale-index sweep match only the exact archive shape inside the vault root; a request value never becomes a filesystem path without the existing containment and safe-base-name rules.
- **Trust boundaries:** the archive is another folder of the same repository; the delete and list calls to git-rest use the same gateway secret and initiator header as `WriteFile`.
- **What can hang or retry forever:** none — the move-back is two bounded git-rest calls and the sweep one list plus deletes.
- **What must be validated:** the archive path shape (numeric date segments, safe base name), the status value, and the live-vs-archive distinction on every write so a write cannot land in `archive/` or create a duplicate page.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 (prompt 011) | Reopen and write move-back: archive occupant checks on create and readdress, `DeleteFile`/`ListFiles` on the git-rest client, move-back/heal before any write, stale-index archive find via git-rest, race and two-clone merge tests | 1, 2, 3 | 1, 2, 3 | spec 003 prompts 006, 007 |
| 2 (prompt 012) | Memory and build-peak tests (40,000 archived pages), README, `## Unreleased` CHANGELOG bullet | 4 | 4, 5 | prompts 006, 007, 011 |

## Do-Nothing Option

Without the write side, an archived task reopened or patched would leave a duplicate file or write inside `archive/`, and the archive cleanup could not be switched on for any vault without that risk.
