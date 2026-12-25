---
status: completed
spec: [004-archive-task-writes]
summary: Added the 40,000-archived-page memory/peak/list test in pkg/archivememory/archive_memory_test.go, removed per-entry allocations in archive key-map construction to keep the build peak within the bar, and documented archived task pages in README.md and CHANGELOG.md.
execution_id: 0f442755-31cc-5a31-a46b-329a129c5272-exec-012-spec-004-archive-memory-docs
dark-factory-version: dev
created: "2026-12-23T22:30:00Z"
queued: "2026-12-23T21:41:16Z"
started: "2026-12-25T08:31:42Z"
completed: "2026-12-25T08:43:05Z"
---

# Archive memory bound, build-peak test, README and CHANGELOG

<summary>
- A large archive of finished task pages stays within a small, fixed memory bound.
- A full rebuild of a vault with 40,000 archived pages stays inside the existing build-peak bar.
- Archived pages never leak into the live task slice or into the task list response.
- The README documents how archived task pages resolve, that they are excluded from the list, and the 503 answer until the archive scan succeeds.
- The changelog records the change under an Unreleased heading.
</summary>

<objective>
Pin the archive table's memory cost and build-peak behaviour with a dedicated test over 40,000 archived pages, and document the archived-page lookup, the list exclusion and the fail-closed 503 so an operator knows what to expect before archiving is switched on for a vault.
</objective>

<context>
Read docs/dod.md and .golangci.yml for project conventions (no repo-root CLAUDE.md exists).

Repo facts verified for this work:
- `go test ./pkg/archivememory -run TestArchiveIndexMemory -count=1 -v` matches a plain top-level Go test in `pkg/archivememory` (outside the Ginkgo-suite package `pkg`); add the named function `TestArchiveIndexMemory` in `pkg/archivememory` (`package archivememory_test`, which may import `pkg/handler` for the list path).
- `CHANGELOG.md` may already carry an `## Unreleased` section above the released sections (v0.97.x); add the bullet under the existing `## Unreleased` (create it above the top section only if absent) and keep every archive bullet there.
- The byte-identical list assertion drives the real router list path (`handler.NewHandler` + `GET /api/v1/tasks` via `httptest`) for the same fixture with and without the archive folder. `handler.NewHandler` takes 13 arguments and no existing `pkg` test constructs it; for `GET /api/v1/tasks` the minimal deps are the index, the store and the clock — pass nil for publisher, refs and links.

Read before changing anything:
- `pkg/build_peak_allocation_test.go` — `buildPeakBaselineBytes` (115186736), `TestBuildPeakAllocation`, the `/memory/classes/heap/objects:bytes` sampling via `runtime/metrics`, `runtime.GC()`, and the git-committed fixture pattern so the build takes the production export path.
- `pkg/archive.go`, `pkg/index.go` (`Build`, `QueryTasks`, `TaskParts`), `pkg/metrics.go` — the archive table and gauges from spec 003 prompts 006-007.
- `pkg/handler/task_content_test.go` — the HTTP list fixture, if the byte-identical assertion is done through the router.
- `README.md` — the Endpoints table, the "List responses" paragraph, and the "Writes" section where the archived-page lookup and the 503 belong.
- `CHANGELOG.md` — top of file: add the bullet under `## Unreleased` above the released sections.
- `docs/dod.md` — Definition of Done: README updated when an endpoint/flag changes; CHANGELOG bullet under `## Unreleased`.

Patterns: errors wrapped with `github.com/bborbe/errors`; Ginkgo v2 / Gomega; `.golangci.yml` funlen 80 / gocognit 20 / nestif. Coding plugin docs: `go-error-wrapping-guide.md`, `go-testing-guide.md`, `go-time-injection.md`, `go-composition.md`.

Lessons from spec 003's ten review rounds: take time from the injected clock (never `time.Now()`); check `ctx.Err()` in every loop over pages; read git paths with `BatchReader.ReadManyAt` not one `git show` per page; resolve archive entry + state under one lock with `LookupArchivedTask`; page-stat forgetting lives inside the removal functions; a test comparing exact list bodies must normalize `index_age_seconds`; every new exported interface carries a `//counterfeiter:generate` directive; run the Makefile's golangci-lint v2.14.0 on `./pkg/...` before finishing.
</context>

<requirements>
1. Add `func TestArchiveIndexMemory(t *testing.T)` in `pkg/archivememory` (file `pkg/archivememory/archive_memory_test.go`, plain `testing`):
   - Build a temp vault fixture with 40,000 small archived pages under `25 Tasks/archive/2026/12/01/` (minimal frontmatter: `status: completed`, `task_identifier`, no body) and 2,000 live pages of ~15 KB each under `25 Tasks/`, committed to git so the build takes the export path (same fixture shape as `pkg/build_peak_allocation_test.go`).
   - Measure the retained heap delta after `Build` and `runtime.GC()`, read from `/memory/classes/heap/objects:bytes` (the measured value, never a constant), against the same fixture without archived pages: must be ≤ 32 MiB. Measure each fixture with the other index dropped and `runtime.GC()` before reading (or in separate runs), so both indexes are not counted in one delta.
   - Measure the full-build peak live heap and assert it is within the existing bar: `buildPeakBaselineBytes * 60 / 100` (the same expression `TestBuildPeakAllocation` uses).
   - Assert `QueryTasks(ctx, TaskFilter{})` returns exactly the 2,000 live rows and no archived title.
   - Drive the router list path (`handler.NewHandler` + `GET /api/v1/tasks` via `httptest`) and assert the response does not contain any archived page title and is byte-identical with and without the archive pages (normalize `index_age_seconds`, as `pkg/handler/archive_test.go`'s `normalizedListBody` does, or pin the index clock with `SetClock`, because the field is a wall-clock reading).
   - Print the measured retained delta, build peak and row count with `t.Logf`, so `-v` shows them.
   - The test must fail if archived pages are held in the live task slice (the row count and retained delta assertions catch it).
   - Keep the fixture fast enough for `make precommit`: 40,000 tiny files is the spec's requirement; write them directly (no per-file git commit), commit once.

2. `README.md`: add a section (or extend the Endpoints / List responses section) carrying the literal phrase `archived task pages`, stating:
   - archived task pages under `<tasks_dir>/archive/YYYY/MM/DD/` resolve by `task_identifier`, title and slug on `GET /api/v1/tasks/{id}` and on the write routes;
   - archived finished pages are excluded from `GET /api/v1/tasks` (items, `total` and cache); an archived page that is not finished is listed with its archived path until its first write heals it back to the live folder;
   - a lookup that misses the live rows answers 503 `{"error":"archive_index_unavailable"}` until the archive scan has succeeded (never 404), and a create answers 503 and writes nothing;
   - the two gauges `vault_api_archive_unreadable_pages` and `vault_api_archive_nonterminal_pages`;
   - a failed move-back delete answers 500 `{"error":"archive_move_failed","archived_path":"<archived path>"}`.
   - The literal phrases `archived task pages` and `archive_index_unavailable` must each appear at least once.

3. `CHANGELOG.md`: add one `- feat: **...**` bullet under the existing `## Unreleased` section at the top of the file (currently above `## v0.97.2`; the part 1 archive table, lookup fallback, list visibility, 503 and gauges are already recorded there by the earlier prompts — do not duplicate them). The new bullet describes this prompt's work: the archived-page write side (reopen/move-back/heal, sweep of stale archive copies), the 40,000-page memory bound with `pkg/archivememory/archive_memory_test.go`, and the README documentation, naming the changed files in the existing bullet style. Create `## Unreleased` above the newest version section only if it is absent; do not add a second `## Unreleased` section. The bullet must contain the substring `archiv` so `awk '/^## /{sec=$0} /archiv/{print sec}' CHANGELOG.md` prints only `## Unreleased`, and it must contain `archive_memory_test.go` or `40,000` so the verification grep finds it.

4. Before finishing: re-run `<verification>` and confirm it passes; walk acceptance criteria AC4 (40,000 archived pages ≤ 32 MiB retained heap, build peak within the bar, QueryTasks returns exactly the live rows, list excludes archived titles and is byte-identical) and AC5 (no archive folder means no behaviour change; precommit green; CHANGELOG under `## Unreleased`; README carries `archived task pages` and `archive_index_unavailable`) against the change.
</requirements>

<constraints>
- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile. The memory-footprint goal's merged functions stay intact.
- 40,000 archived pages add at most 32 MiB to the retained index heap and keep the full rebuild inside the existing peak bar (`buildPeakBaselineBytes` × 60%).
- No new HTTP route and no new request parameter; no new configuration.
- `CHANGELOG.md` bullet under `## Unreleased`; `README.md` documents the archived-page lookup, the list exclusion and the fail-closed 503.
- Tests use throwaway vaults in a temp folder, never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega (plain `testing` is acceptable for the named top-level tests the spec requires).
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` — must pass.

Run `go test -mod=mod ./pkg/archivememory -run '^TestArchiveIndexMemory$' -count=1 -v` — must pass, contain `--- PASS: TestArchiveIndexMemory` and print the measured retained delta, build peak and row count.

Run `go test -mod=mod ./pkg -run TestBuildPeakAllocation -count=1 -v` — the existing peak bar must still pass.

Run `awk '/^## /{sec=$0} /archiv/ && sec=="## Unreleased"{found=1} END{print found?"## Unreleased":"MISSING"}' CHANGELOG.md` — must print `## Unreleased`. Then `awk '/^## /{sec=$0} /archive_memory_test\.go|40,000/{if (sec=="## Unreleased") print "bullet found under: " sec}' CHANGELOG.md` — must print `bullet found under: ## Unreleased`.

Run `grep -c 'archived task pages' README.md` and `grep -c 'archive_index_unavailable' README.md` — each must print a number ≥ 1.
</verification>
