---
status: completed
spec: [004-archive-task-writes]
summary: Added the archived-page lock isolation guard, completed the README write-side documentation, updated the Unreleased CHANGELOG bullet, and verified the 40,000-page memory/peak test with make precommit passing.
execution_id: 0f442755-31cc-5a31-a46b-329a129c5272-exec-009-spec-004-archive-memory-docs
dark-factory-version: dev
created: "2026-12-25T08:30:00Z"
queued: "2026-12-25T08:46:46Z"
started: "2026-12-25T08:46:51Z"
completed: "2026-12-25T08:51:37Z"
branch: dark-factory/archive-task-writes
task: 0f442755-31cc-5a31-a46b-329a129c5272
---

# Archive memory bound, build-peak test, lock isolation guard, README and CHANGELOG

<summary>
- A large archive of 40,000 finished task pages stays within a small, fixed memory bound.
- A full rebuild of a vault with 40,000 archived pages stays inside the existing build-peak bar.
- Archived pages never leak into the live task slice or into the task list response, and the list response is byte-identical with and without the archive folder.
- An archived page carrying lock fields is not listed as a live lock and cannot be locked.
- The README documents how archived task pages resolve, that they are excluded from the list, and the fail-closed 503 until the archive scan succeeds.
- The changelog records the change under an Unreleased heading.
</summary>

<objective>
Pin the archive table's memory cost and build-peak behaviour with a dedicated test over 40,000 archived pages, guard the lock isolation of archived pages, and document the archived-page lookup, the list exclusion, the fail-closed 503 and the write-side move-back so an operator knows what to expect before archiving is switched on for a vault.
</objective>

<context>
Read `docs/dod.md` and `.golangci.yml` for project conventions (there is no repo-root `CLAUDE.md`).

Repo facts verified at HEAD for this work:
- `pkg/build_peak_allocation_test.go` (package `vaultapi_test`) already defines `buildPeakBaselineBytes uint64 = 115186736`, `startPeakHeapSampler()` / `(*peakHeapSampler).stop()`, `readHeapObjects()` reading `/memory/classes/heap/objects:bytes`, `gitCommitFixture(t, vaultPath)`, `writePeakFixture(t, vaultPath)` (2,000 live pages of ~15 KB, committed once), and `TestBuildPeakAllocation` using the bar `buildPeakBaselineBytes * 60 / 100`. `testMetrics` (`pkg/index_test.go`) and `vaultapi.NewNoopMetrics()` are available in the same package.
- `go test ./pkg/archivememory -run TestArchiveIndexMemory -count=1 -v` matches a plain top-level Go test in `pkg/archivememory` (`package archivememory_test`, which may import `pkg/handler`), outside the Ginkgo-suite package `pkg`. Add `TestArchiveIndexMemory` in `pkg/archivememory/archive_memory_test.go`.
- `handler.NewHandler` signature is `NewHandler(ctx, index, store, gatewaySecret, vaultPath, tasksDir, vaultName, writer, clock, taskPublisher, refs, links, changes ...*stream.Hub) http.Handler`. For `GET /api/v1/tasks` the minimal deps are index, store and clock; pass `""` for gatewaySecret (no auth middleware), `nil` for writer, taskPublisher, refs and links. The list path (`handleListTasks`) uses the index, store, clock and its internal list cache.
- `pkg/archive_cost_internal_test.go` already pins lookup cost over 40,000 archive entries in memory (no allocs for a miss); `TestArchiveIndexMemory` complements it with the real-build retained heap and peak bar.
- `pkg/archive.go` and `pkg/index.go`: the archive table stores one small `ArchiveEntry` per page (identifier, title, slug, path, status; `Raw` only for unreadable pages), `Build` reads the export/git path, `QueryTasks(ctx, TaskFilter{}) ([]TaskItem, int, int64)` returns live rows plus readable archived non-terminal rows, and `ArchivedEntries()` returns the table sorted by `Path`.
- `pkg/lock_projection_test.go` has `Context("live lock list")` with `newIndex(lockEnabled bool)` and `now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)`; `index.LiveLocks(now)` returns live lock rows only. `pkg/handler/lock.go` `resolveLockTask` uses `index.GetTask` (live rows) and rejects non-direct-child paths; lock routes do not fall back to the archive table.
- `CHANGELOG.md` currently has no `## Unreleased` section: the top heading is `## v0.98.0`, which already carries the spec 003 archive bullets. Add `## Unreleased` above `## v0.98.0` and put the new bullet there.
- `README.md` currently has sections `## Endpoints`, `## List responses` (paragraph under the endpoints), `## Task file lock`, `## Writes`, `## Readiness`, `## Run`, `## Build`; there is no archived-task section yet.
- `docs/dod.md` requires `README.md` updated when an endpoint/flag changes and a `CHANGELOG.md` bullet under `## Unreleased`, above the newest version section.

<!-- Open question for reviewer: Spec Desired Behavior 4 (live lock blocks the move, including a lock taken after the snapshot, with the cleanup runner re-checking and skipping) is implemented in bborbe/vault-cli's cleanup command, which this spec lists as a Non-goal ("Moving pages into the archive: bborbe/vault-cli's cleanup command"). This prompt adds only the vault-api-side guard (an archived page carrying lock fields is not in LiveLocks and lock routes keep resolving live rows only). The cleanup-runner race test belongs in vault-cli. The spec's Suggested Decomposition labels this row DB4; confirm whether any additional vault-api work is intended. -->

Patterns: errors wrapped with `github.com/bborbe/errors`; exported items carry GoDoc; Ginkgo v2 / Gomega (plain `testing` for `TestArchiveIndexMemory`, as `TestBuildPeakAllocation` uses); `.golangci.yml` funlen 80 / gocognit 20 / nestif. Coding plugin docs (in-container paths): `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`, `go-error-wrapping-guide.md`, `go-time-injection.md`, `go-composition.md`, `changelog-guide.md`, `documentation-guide.md`.

Lessons from spec 003's review rounds: take time from the injected clock (never `time.Now()`); check `ctx.Err()` in every loop over pages; a test comparing exact list bodies must normalize `index_age_seconds` (or pin the index clock with `index.SetClock`); archive paths are only the canonical `<tasksDir>/archive/YYYY/MM/DD/<name>.md`; run the Makefile's golangci-lint v2.14.0 on `./pkg/...` before finishing.
</context>

<requirements>
1. Add `func TestArchiveIndexMemory(t *testing.T)` in `pkg/archivememory/archive_memory_test.go` (package `archivememory_test`, plain `testing`):
   - Build a temp vault fixture with 40,000 small archived pages under `25 Tasks/archive/2026/12/01/` (minimal frontmatter: `status: completed`, `task_identifier`, no body; use distinct names such as `Archived-00000` so an archived title never collides with a live title) and 2,000 live pages of ~15 KB each under `25 Tasks/` (same fixture shape as `pkg/build_peak_allocation_test.go`), committed to git with `gitCommitFixture` so the build takes the production export path. Write the files directly and commit once (no per-file git commit) so the fixture stays fast enough for `make precommit`.
   - Build a second fixture with only the 2,000 live pages and no `archive/` folder as the baseline.
   - Measure the retained heap delta after `Build` and `runtime.GC()`, read from `/memory/classes/heap/objects:bytes` with the existing `readHeapObjects()` helper (the measured value, never a constant), against the same fixture without archived pages: must be ≤ 32 MiB. Measure each fixture with the other index dropped (`index = nil`) and `runtime.GC()` before reading, so both indexes are not counted in one delta.
   - Measure the full-build peak live heap with `startPeakHeapSampler()` / `stop()` around a full `Build` of the archive fixture and assert it is within the existing bar: `buildPeakBaselineBytes * 60 / 100` (the same expression `TestBuildPeakAllocation` uses).
   - Assert `QueryTasks(ctx, vaultapi.TaskFilter{})` returns exactly the 2,000 live rows and no archived title.
   - Drive the router list path (`handler.NewHandler` + `GET /api/v1/tasks` via `httptest`) for both indexes and assert: the response does not contain any archived page title; the response is byte-identical with and without the archive pages. Normalize `index_age_seconds` before comparing (decode the JSON object, delete `index_age_seconds`, re-marshal), because the field is a wall-clock reading. Pass `""` gatewaySecret, `nil` writer/publisher/refs/links and a `libtime.NewCurrentDateTime()` clock; use `storage.NewPageStorage` with `TasksDir: "25 Tasks"`, `GoalsDir: "24 Goals"`.
   - Assert the no-archive fixture's index rows, `QueryTasks` result and list response are unchanged compared with a build of the same live pages with no `archive/` folder (AC5's "no archive folder means no behaviour change").
   - Print the measured retained delta, build peak and row count with `t.Logf`, so `-v` shows them.
   - The test must fail if archived pages are held in the live task slice (the 2,000-row count and the retained-delta assertions catch it).

2. Lock isolation guard (vault-api half of Desired Behavior 4):
   - Add a Ginkgo spec in `pkg/lock_projection_test.go` inside the `"live lock list"` context: write a live page carrying lock fields and an archived page under `25 Tasks/archive/2026/12/01/` also carrying `lock_id` / `lock_valid_until` / `lock_cluster` / `lock_job` / `lock_keys`; build with `newIndex(true)`; assert `index.LiveLocks(now)` lists only the live page and never the archived path. Assert `index.GetTask` does not resolve the archived page's identifier to a live row (the lock routes resolve live rows only).
   - Do not change `pkg/handler/lock.go` or the lock projection: archive entries hold no lock fields and lock routes keep resolving live rows only.

3. `README.md`: add a section (or extend the `## Writes` / `## List responses` sections) carrying the literal phrase `archived task pages`, stating:
   - archived task pages under `<tasks_dir>/archive/YYYY/MM/DD/` resolve by `task_identifier`, title and slug on `GET /api/v1/tasks/{id}` and on the write routes;
   - archived finished pages are excluded from `GET /api/v1/tasks` (items, `total` and cache); an archived page that is not finished is listed with its archived path until its first write heals it back to the live folder;
   - a lookup that misses the live rows answers 503 `{"error":"archive_index_unavailable"}` until the archive scan has succeeded (never 404), and a create answers 503 and writes nothing;
   - a write to an archived task moves the page back to the live folder first (write live, delete archive), a non-terminal archived page is healed by its first write or reopen, a create without `reopen: "terminal"` is refused 409 `task_exists` naming the archived path, and a reopen of a terminal archived page answers 200 `reopened: true`;
   - a failed move-back delete answers 500 `{"error":"archive_move_failed","archived_path":"<archived path>"}` and the next write removes the leftover copy;
   - the two gauges `vault_api_archive_unreadable_pages` and `vault_api_archive_nonterminal_pages`.
   - The literal phrases `archived task pages` and `archive_index_unavailable` must each appear at least once.

4. `CHANGELOG.md`: create `## Unreleased` above the existing `## v0.98.0` heading (it is currently absent) and add one `- feat: **...**` bullet under it describing this spec's work: the archived-page write side (reopen/move-back/heal, stale-index sweep, `archive_move_failed`), the 40,000-page memory bound with `pkg/archivememory/archive_memory_test.go`, the lock isolation guard, and the README documentation, naming the changed files in the existing bullet style. Do not duplicate the spec 003 archive bullets already under `## v0.98.0`; do not add a second `## Unreleased`. The bullet must contain the substring `archiv` so `awk '/^## /{sec=$0} /archiv/ && sec=="## Unreleased"{found=1} END{print found?"## Unreleased":"MISSING"}' CHANGELOG.md` prints `## Unreleased`, and it must contain `archive_memory_test.go` or `40,000` so the second verification awk finds it under `## Unreleased`.

5. Before finishing: re-run `<verification>` and confirm it passes; walk acceptance criteria AC4 (40,000 archived pages ≤ 32 MiB retained heap, build peak within the bar, `QueryTasks` returns exactly the live rows, list excludes archived titles and is byte-identical) and AC5 (no archive folder means no behaviour change; precommit green; CHANGELOG under `## Unreleased`; README carries `archived task pages` and `archive_index_unavailable`) against the change.
</requirements>

<constraints>
- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile. The memory-footprint goal's merged functions stay intact.
- 40,000 archived pages add at most 32 MiB to the retained index heap and keep the full rebuild inside the existing peak bar (`buildPeakBaselineBytes` × 60%).
- No new HTTP route and no new request parameter; no new configuration.
- `CHANGELOG.md` bullet under `## Unreleased`; `README.md` documents the archived-page lookup, the list exclusion and the fail-closed 503.
- Tests use throwaway vaults in a temp folder, never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega (plain `testing` is acceptable for `TestArchiveIndexMemory`).
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run `make precommit` — must pass.

Run `go test -mod=mod ./pkg/archivememory -run '^TestArchiveIndexMemory$' -count=1 -v` — must pass, contain `--- PASS: TestArchiveIndexMemory`, and print the measured retained delta, build peak and row count.

Run `go test -mod=mod ./pkg -run TestBuildPeakAllocation -count=1 -v` — the existing peak bar must still pass.

Run `go test -mod=mod ./pkg -run TestVaultApi -ginkgo.focus='Lock projection' -ginkgo.fail-on-empty -ginkgo.v` — must report at least one spec passed, including the archived-page lock guard.

Run `awk '/^## /{sec=$0} /archiv/ && sec=="## Unreleased"{found=1} END{print found?"## Unreleased":"MISSING"}' CHANGELOG.md` — must print `## Unreleased`.

Run `awk '/^## /{sec=$0} /archive_memory_test\.go|40,000/{if (sec=="## Unreleased") print "bullet found under: " sec}' CHANGELOG.md` — must print `bullet found under: ## Unreleased`.

Run `grep -c 'archived task pages' README.md` and `grep -c 'archive_index_unavailable' README.md` — each must print a number ≥ 1.
</verification>
