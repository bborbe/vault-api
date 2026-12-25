---
status: completed
spec: [004-archive-task-writes]
summary: 'Implemented archive write safety: git-rest DeleteFile/ListFiles with FileClient writers, create/reopen/heal against archived occupants, shared move-back before every id-addressed write, stale-index sweep with race and two-clone heal tests, and CHANGELOG update; make precommit passes.'
execution_id: 0f442755-31cc-5a31-a46b-329a129c5272-exec-011-spec-004-archive-writes
dark-factory-version: dev
created: "2026-12-23T22:30:00Z"
queued: "2026-12-23T21:41:16Z"
started: "2026-12-25T07:56:42Z"
completed: "2026-12-25T08:31:41Z"
---

# Reopen and write move-back: archive occupant checks, git-rest delete, heal and race safety

<summary>
- A create for a task that already exists in the archive is refused and names the archived path, so no second file is written.
- A reopen of a finished archived task writes the live page first and then deletes the archived copy, leaving exactly one file.
- An archived page that was reopened elsewhere and ended up in the archive is healed back to the live folder by its first write.
- Every write to an archived task (patch, body replace, status, phase, approve, readdress, field delete, answer) moves the page back to the live folder before it is rewritten.
- A failed delete after a successful live write answers 500 naming the archived path, and the next write removes the leftover copy.
- A concurrent archive move and reopen ends with exactly one live file carrying the reopened content.
- The git-rest client can delete a file and list files, with the same gateway headers as a write.
</summary>

<objective>
Make every write that reaches an archived task safe: a create that would duplicate an archived page is refused with 409 naming the archived path, a reopen or any write moves the page back into the live tasks folder first (write live, then delete archive), and the move-back survives a stale index and a race with the cleanup runner's move — so a finished task is never silently duplicated and never rewritten inside `archive/`.
</objective>

<context>
Read docs/dod.md and .golangci.yml for project conventions (no repo-root CLAUDE.md exists).

Repo and git-rest facts verified for this work:
- git-rest's file list route is `GET /api/v1/files/?glob=<pattern>` and answers a JSON array of vault-relative paths (git-rest `pkg/handler/files_list.go`, `pkg/git/git.go` `ListFiles`). Its glob is matched with Go `filepath.Match` against the full path, where `*` does not cross `/`, so `<tasksDir>/archive/*/*/*/*.md` is valid (one `*` per date segment) and the glob must be URL-escaped because the tasks dir name contains a space.
- git-rest's delete route is `DELETE /api/v1/files/{path}` and answers 200 `{"ok":true}`, or 404 when the file is missing; a 404 delete means "already gone" and is a success for the sweep.
- The spec's evidence commands `go test -race ./pkg/... -run TestArchiveMoveRacesReopen -count=1 -v` and `go test ./pkg/... -run TestArchivedReopenFromAnotherClusterIsHealed -count=1 -v` match plain top-level Go test functions. Put the two named test functions in `pkg/handler` (it has the `NewHandler` router and throwaway-vault fixture), so `./pkg/...` picks them up. The Ginkgo suite name there is `TestHandler`.
- `writeResponse` already carries `Path`; `TaskDocument` carries `Reopened` but not `Path` — requirement 3 adds an optional `path` JSON field to `TaskDocument`.

Read before changing anything:
- `pkg/archive.go`, the archive state on `Index` and the handler lookup fallback from spec 003 (`LookupArchivedTask`, `GetArchivedTask`, `ArchiveState`, `ArchivedEntries`, `parseArchivePath`, `scanArchive`, `resolveArchivedTaskItem`, `ApplyArchiveEntryFields`, `loadArchivedDocument`).
- `pkg/gitrest/client.go` — `Client`, `WriteFile`, `encodePath`, `NewClient`, `StatusError`, `HeaderGatewayInitator`, `HeaderGatewaySecret`, `health.Start`.
- `pkg/gitrest/refs.go` — `newRequest`, `do` (the shared request/decoding helper pattern with `*StatusError` and `ErrClaimConflict`).
- `pkg/gitrest/client_test.go` — the `httptest.Server` client fixture.
- `pkg/indexing_writer.go` — `indexingWriter`, `WriteFile`, `apply`, `kindOf`, `var _ gitrest.Client = &indexingWriter{}`.
- `pkg/pull.go` — `FileWriter` interface (separate from `gitrest.Client`; keep it WriteFile-only — the indexing decorator uses its own wider inner interface, see requirement 1).
- `pkg/local_file_writer.go` — `localFileWriter`, `NewLocalFileWriter`, `resolve` (the inner writer used by `NewIndexingWriter` and assigned to `gitrest.Client` in `main.go`; requirement 1 adds `DeleteFile` and `ListFiles`).
- `pkg/indexing_writer_test.go` — `diskWriter`, `refusedWriter` (test types implementing the inner writer interface).
- `pkg/handler/task_content.go` — `handleCreateTask`, `answerOccupiedPath`, `occupantAtPath`, `prepareCreateFrontmatter`, `reopenTerminalTask`, `indexCreatedTask`, `writeTaskExists`, `handlePatchTask`, `handleReaddressTask`, `handlePutTaskContent`, `serveWorkingTreeDocument`, `loadCommittedDocument`.
- `pkg/handler/write.go` — `document`, `loadDocument`, `readDocument`, `persist`, `write`, `handlePatchStatus`, `handlePatchPhase`, `handleApprove`.
- `pkg/handler/task_answer.go` — `handlePatchTaskAnswers` (writes `document.writer.WriteFile` directly, not through `persist`).
- `pkg/handler/delete_field.go` — `handleDeleteField` (goes through `loadDocument` + `persist`).
- `pkg/handler/write_test.go` — `fakeWriter`, `writeCall`; `pkg/handler/task_content_test.go` — the throwaway-vault HTTP fixture. `pkg/index_test.go`'s `initGitRepo`/`commitAll`/`runGit` live in `package vaultapi_test` and are not importable from `pkg/handler`; handler tests shell out to `git` with `exec.Command` (as `pkg/handler/archive_test.go` already does).
- `pkg/handler/multi_vault_write_test.go` and `pkg/handler/goal_topic_multi_vault_write_test.go` — other test types implementing `gitrest.Client`.

Patterns: errors wrapped with `github.com/bborbe/errors`; exported items carry GoDoc; Ginkgo v2 / Gomega; `.golangci.yml` funlen 80 / gocognit 20. Coding plugin docs: `go-error-wrapping-guide.md`, `go-testing-guide.md`, `go-time-injection.md`, `go-composition.md`.
</context>

Lessons from spec 003's ten review rounds — follow these from the start, the reviewer checks each:
- One read lock: resolve an archived entry and its `ArchiveState` together with `Index.LookupArchivedTask(id)`; never pair `ArchiveState()` with a separate `GetArchivedTask` call (a build publishing unavailable between two reads turns into a silent miss or a free identifier). Handler callers check the returned state and fail closed with 503 `archive_index_unavailable`.
- Page-stat cache: the `refreshStat` entry is forgotten inside the removal functions (`batchCommit.removeArchive/removeTask/removeGoal/removeTopic`, `Index.RemoveTask/RemoveGoal/RemoveTopic`) via `forgetRemovedPathStatLocked`; a new removal path must go through those functions and never delete the map entry by hand. A page removed and restored with the same size+mtime must be re-read.
- Cancelled context: check `ctx.Err()` at the top of every loop that reads pages, publishes events or walks a change list (changed-set work, attached page changes, watch event batches, emitter chunks).
- Injected clock: take time from `i.clock.Now().Time()` (Index) or the injected `libtime.CurrentDateTime`; never `time.Now()` in production code (retry throttle, builtAt, tests pin it with `SetClock`).
- Git batch reads: read many paths at one commit with `BatchReader.ReadManyAt` (`git cat-file --batch`, one process), not one `git show` per page; keep only identifiers/flags, never every page body, and chunk bulk reads (e.g. 256 pages) so peak memory is O(chunk).
- Archive removals/additions go through one `refreshBatch` commit per tick (attached `ApplyPageChanges`, watch tick batch, changed-set work), never one table rebuild per page.
- Linter limits: `.golangci.yml` gocognit 20, nestif, funlen 80 — extract helpers instead of nesting; run the Makefile's golangci-lint v2.14.0 on `./pkg/...` before finishing.
- Every new exported interface carries a `//counterfeiter:generate` directive; errors use `github.com/bborbe/errors` (`errors.Errorf`/`Wrapf`, never `fmt.Errorf`); tests comparing exact list bodies normalize `index_age_seconds`; archive paths are only the canonical `<tasksDir>/archive/YYYY/MM/DD/<name>.md`.

<requirements>
1. git-rest client (`pkg/gitrest/client.go`):
   - Add to the `Client` interface, each with GoDoc:
     - `DeleteFile(ctx context.Context, path string) error` — sends `DELETE {baseURL}/api/v1/files/{encodePath(path)}` with `HeaderGatewayInitator` and (when set) `HeaderGatewaySecret`, feeds `health.Start("delete file")` when health is attached, returns nil on 2xx and a wrapped `*StatusError` on non-2xx.
     - `ListFiles(ctx context.Context, glob string) ([]string, error)` — sends `GET {baseURL}/api/v1/files/?glob=<url.QueryEscape(glob)>` with the same headers, decodes the JSON array of vault-relative paths, feeds `health.Start("list files")`, returns a wrapped `*StatusError` on non-2xx. Document in the GoDoc that git-rest matches `glob` with Go `filepath.Match` against the full vault-relative path, so `*` does not cross `/` and one `*` per path segment is required.
   - Implement both on `client` reusing the existing header/health/error handling shape from `WriteFile` and `refs.go` `do` (with the 409 note above). Add specs in `pkg/gitrest/client_test.go` whose full text contains `Archive`: delete escapes the path (`/api/v1/files/25%20Tasks/...`) and sends both headers; a non-2xx becomes `*StatusError`; list escapes the glob query with exactly `glob=25+Tasks%2Farchive%2F%2A%2F%2A%2F%2A%2FBeta.md` for glob `25 Tasks/archive/*/*/*/Beta.md` and decodes the array. Do not route a 409 from delete or list through `do`'s claim-conflict mapping (`ErrClaimConflict`); every non-2xx on these two routes must surface as a wrapped `*StatusError`.
   - Implement `DeleteFile` and `ListFiles` on `indexingWriter` (`pkg/indexing_writer.go`) so `var _ gitrest.Client = &indexingWriter{}` still compiles. `DeleteFile` deletes through the inner writer and then applies the deletion to the index: an archive path drops its archive entry (`removeArchivePath`), a live task path removes the task row (`RemoveTask`); the removal functions forget the page stat themselves. `ListFiles` delegates to the inner writer. Keep `pkg/pull.go`'s `FileWriter` unchanged: define a wider exported inner interface `FileClient` in `pkg/indexing_writer.go` (GoDoc; `WriteFile` + `DeleteFile` + `ListFiles`), change `NewIndexingWriter` to accept and return `FileClient` so it satisfies `gitrest.Client`, change `main.go`'s `fileWriter()` to return `FileClient`, and add `DeleteFile`/`ListFiles` to `localFileWriter` (`pkg/local_file_writer.go`) — `DeleteFile` removes the resolved path under the existing `resolve` containment check and returns the wrapped `*StatusError` on non-2xx (callers treat a 404 as success), `ListFiles` returns vault-relative paths matching the glob with `filepath.Match` (same semantics as git-rest) — with `NewLocalFileWriter` returning `FileClient`. `main.go` (`fileWriter`, `attachedWriters`) and `pkg/handler/archive_test.go` / `multi_vault_write_test.go` assign it to `gitrest.Client` and will not compile otherwise. Update `pkg/indexing_writer_test.go`'s `diskWriter`/`refusedWriter` for the wider inner interface.
   - Update every type implementing `gitrest.Client` so the suite compiles: `fakeWriter` (`pkg/handler/write_test.go`), the `diskWriter`/`dailyNoteDiskWriter`/`committingWriter` test writers (`pkg/handler/task_create_index_test.go`, `dailynote_test.go`, `entity_events_test.go`; `task_content_test.go` uses them), and the production `localFileWriter` (`pkg/local_file_writer.go`). Add delete/list recording to `fakeWriter` (e.g. `deletes []string`, `files []string` / `listErr`).

2. Create against an archived occupant (`handleCreateTask` / `answerOccupiedPath` / `prepareCreateFrontmatter` in `pkg/handler/task_content.go`):
   - Already implemented in spec 003 — keep and verify: when the live path is free, before writing anything, the code checks the archive table for an occupant matching the request's `title`, its slug, or a `task_identifier` in `request.Frontmatter`.
   - Already implemented in spec 003 — keep and verify: if the archive state is not `ArchiveReady` and no live occupant exists → 503 `{"error":"archive_index_unavailable"}` and write nothing.
   - Archived occupant found:
     - `Unreadable` entry → 409 `task_exists` naming the archived `path` and the entry's title; write nothing.
     - Readable terminal entry (or a non-terminal entry) WITHOUT `reopen: "terminal"` → 409 `task_exists` naming the archived path, identifier and status; write nothing.
     - Readable terminal entry WITH `reopen: "terminal"` → reopen: write the live page `<tasksDir>/<title>.md` with the request's frontmatter and body (same path as `reopenTerminalTask`), then delete the archived file with `DeleteFile`, then run the sweep in requirement 4. Answer 200 with `reopened: true`. The index drops the archive entry and upserts the live row. When the request omits `task_identifier`, the reopened/healed live page inherits the archived entry's `TaskIdentifier` (so a title-only reopen does not silently change the task's identity).
     - Readable non-terminal entry WITH `reopen: "terminal"` → heal first (write live, delete archive, sweep), then answer 409 `task_exists` naming the now-live path and its non-terminal status.
   - The supplied-identifier guard in `prepareCreateFrontmatter` (`deps.index.GetTask(identifier)`) must also consult the archive table: an identifier matching an archived entry's `TaskIdentifier`, or appearing as bytes in an `Unreadable` entry's `Raw`, is refused with 409 `task_exists` naming that archived path. This check runs even when the live path is free, EXCEPT for the archived entry whose path is the one being reopened or healed by this request: a reopen that carries that entry's own `task_identifier` must proceed (exempt only that entry, not every entry sharing the identifier — two archived pages with one identifier must still be refused), otherwise the reopen bullet above is unreachable for a caller that sends the identifier.
   - Already implemented in spec 003 — keep and verify: no archive occupant and archive ready → create exactly as today (201).
   - `answerOccupiedPath` (live path taken) keeps today's behaviour for live occupants.
   - Already implemented in spec 003 — keep and verify: `handleReaddressTask` / `readdressOccupant` (`pkg/handler/task_content.go`) refuses a re-address to a name matching an archived entry with 409 `task_exists` naming the archived path (no file written); a re-address to a free, archive-clean name proceeds as today.

3. Move-back before any write. Implement it once in the shared document write path rather than per handler:
   - A document loaded from an archive entry (spec 003 prompt 006's lookup fallback) records the archived path and the target live path `<tasksDir>/<entry.Title>.md`.
   - Before the content is written, if the document came from the archive: write the new content to the live path with `WriteFile` (first), then delete the archived path with `DeleteFile` (second). Two git-rest calls for the move itself (write then delete), write first so a failure never loses the page; the best-effort sweep of requirement 4 follows.
   - Write failure → existing 502 `git_rest_failed`; nothing changed; the page stays archived.
   - Write succeeds, delete fails → 500 `{"error":"archive_move_failed","archived_path":"<archived path>"}`; the live copy holds the new content; the next successful write to the task deletes the leftover archive copy (requirement 4's sweep, matching `task_identifier`).
   - A delete that answers 404 counts as success (already gone).
   - On success the document's path becomes the live path, the index drops the archive entry and upserts the live row, and responses name the live path: `writeResponse.Path` and the new optional `TaskDocument.Path` field carry the vault-relative page path, and error bodies name it.
   - This must cover every id-addressed write: `PATCH /api/v1/tasks/{id}`, `PUT …/content`, `PATCH …/status`, `PATCH …/phase`, `POST …/approve`, `POST …/readdress`, `PATCH …/answers`, `DELETE …/fields/{key}`. The two routes that write through `document.writer.WriteFile` directly (`handlePutTaskContent`, `handlePatchTaskAnswers`) must go through the same move-back helper.
   - Spec 003 prompt 006 added a read-only guard on archived task writes: `document.archived` set in `loadArchivedDocument`, `refuseArchivedWrite` (409 `archive_task_read_only`) called in `persist`, `handlePutTaskContent` and `handlePatchTaskAnswers`, with specs in `pkg/handler/archive_test.go` asserting 409 `archive_task_read_only` ("Archived task writes stay refused until the write side moves the page back", the attached-vault PATCH spec, and the PATCH-answers spec "Archived write refusals and incomplete list answers"). Replace the refusal with the move-back: remove the guard and update those specs, and cover the same routes with the move-back tests in requirement 5.

4. Stale-index sweep (exactly one copy after a race). The sweep runs after a successful live write on three triggers: every reopen, every move-back, and every successful write to a live task page for which the index still holds a matching archive entry (any write route — after a failed delete the live row resolves first, so a plain write must still sweep). First look the archive entry up from the index under one lock (`LookupArchivedTask`) and return immediately when no entry matches, so the common no-archive path costs nothing; this runs for every task write. Then call `ListFiles` with the static glob `<tasksDir>/archive/*/*/*/*.md` (URL-escaped by the client; never build a glob from the caller-controlled title). Delete only returned paths that satisfy ALL of: `parseArchivePath(tasksDir, p)` matches (exact canonical archive path — its returned name is the bare stem and must equal the live title exactly, equivalently `filepath.Base(p) == title+".md"`); the archive entry and the live page carry the same non-empty `task_identifier` (matching title alone is not enough — another task may share a title); and the live write has already succeeded (never delete before the write succeeded; a failed live write deletes nothing). When either side has no `task_identifier`, delete nothing and log the path at Warning (`glog.Warningf`). On the force path (a reopen or a move-back) the identifier match is skipped: delete every canonical same-title copy returned by `ListFiles` without reading its content, because the index and the local working tree may be stale while git-rest's tree already holds the copy (a reopen that mints a new `task_identifier` or supplies a different one must still leave one copy). Call `DeleteFile` on the qualifying paths, treating a `*StatusError` with status 404 as success. A `ListFiles` failure is logged at Warning (`glog.Warningf`) naming the page path and the sweep error, and the write still answers success; the next write retries the sweep.

5. Tests:
   - `pkg/handler` Ginkgo spec (full text contains `Archive move-back`) covering AC1: fixture with live `25 Tasks/Alpha.md` and archived `25 Tasks/archive/2026/12/01/Beta.md` (status `completed`, identifier `11111111-2222-3333-4444-555555555555`). `POST /api/v1/tasks` with `{"title":"Beta","reopen":"terminal","frontmatter":{"status":"in_progress","phase":"execution"},"body":"reopened"}` → 200 with `reopened: true`; `25 Tasks/Beta.md` exists with the new body; `25 Tasks/archive/2026/12/01/Beta.md` does not exist; `find <vault> -name 'Beta.md'` prints exactly one line, the live path. Without `reopen` the same POST → 409 `task_exists` naming the archived path and writes nothing. A `PATCH /api/v1/tasks/{id}`, `PUT …/content`, `PATCH …/status` and `POST …/approve` on an archived task each leave exactly one file, the live path, and the response (where it carries a path) names the live path. `PATCH …/status` and `POST …/approve` need an archived fixture in a state those routes allow (e.g. archived `status: next`, `phase: todo` for approve; `next → in_progress` for status), since a `completed` page has no outgoing status edge and approve requires `phase: todo`. Also a spec for the write-succeeds-delete-fails path: 500 `archive_move_failed` with the archived path, and the next write removes the leftover.
   - `pkg/handler` top-level Go test `func TestArchiveMoveRacesReopenLeavesOneCopy(t *testing.T)` (real git vault fixture + a git-rest stub that writes, deletes and commits in that repo, and serves `ListFiles` from the repo's files): drives both interleavings — (a) the move commits first while the index is stale: reopen writes the live page, finds the archive copy through `ListFiles` (a tree read, not the index) and deletes it; (b) the reopen commits first: the modelled move is skipped because the page is no longer terminal. After each interleaving `find <vault> -path '*<name>.md'` prints exactly one line, the live path with the reopened content. Logs the interleaving names. Must pass under `-race`.
   - `pkg/handler` top-level Go test `func TestArchivedReopenFromAnotherClusterIsHealed(t *testing.T)`: two real git clones of one vault; clone A commits the move `25 Tasks/Delta.md` → `25 Tasks/archive/2026/12/01/Delta.md`; clone B on the old head reopens `Delta` (status `in_progress`) and pushes; the merge carries B's edit into the archive copy so the page exists only at the archive path with a non-terminal status. Drive vault-api against that vault: before any write, `GET /api/v1/tasks?status=in_progress` contains `Delta` with its archived path, `vault_api_archive_nonterminal_pages{vault}` reads 1, and `GET /api/v1/tasks/Delta` returns 200 with the reopened content; a `PATCH /api/v1/tasks/Delta` (or `POST /api/v1/tasks` with `reopen: "terminal"`) moves the page back; afterwards `find <vault> -name 'Delta.md'` prints exactly one line, the live path with the reopened content, the archive path is gone, the gauge reads 0, and a second write on the task succeeds.
   - `pkg/handler` spec covering the sweep's `ListFiles` failure: a reopen whose `ListFiles` returns an error answers 200 with the reopened document and a Warning log line naming the page path and the error; the page is live and the archive copy (if any) is left for the next write.
   - `pkg/handler` specs for the sweep safety rules: a leftover archive copy with the same title and the same `task_identifier` is deleted by a plain live write; a same-title archive copy with a different `task_identifier` stays on a plain live write; an archive copy with no identifier (either side) stays and logs the path on a plain write; a reopen or move-back deletes every same-title archived copy returned by `ListFiles` (including a stale-index copy with a different or minted identifier) and a reopen of a live terminal page with a same-identifier archived leftover succeeds and deletes the leftover; a failed live write deletes nothing; a 404 from `DeleteFile` is treated as success.
   - `pkg/handler` spec for the move-back write-failure path (spec Failure Mode "git-rest unavailable during the move-back"): `WriteFile` fails → 502 `git_rest_failed`, nothing deleted, the page stays archived at its archive path.
   - `pkg/gitrest` specs for `DeleteFile` and `ListFiles` as in requirement 1.
   - `pkg/indexing_writer_test.go` specs for `DeleteFile` (archive path drops the archive entry; live task path removes the task row; a path that is neither is a no-op) and `ListFiles` delegation, plus `localFileWriter.DeleteFile`/`ListFiles` specs.
   - Tests log the observed status codes, the `find` count and the gauge readings they assert.

6. Before finishing: re-run `<verification>` and confirm it passes; walk acceptance criteria AC1, AC2 and AC3 and Desired Behaviors 1, 2 and 3 against the change.
</requirements>

<constraints>
- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile.
- No new HTTP route and no new request parameter; the only new responses are the 503 `archive_index_unavailable` error body on the existing task routes, the 500 `archive_move_failed` body on a failed move-back delete, and the existing 409 `task_exists` / 422 `invalid_frontmatter` bodies naming an archived path, plus the new optional `path` field on `TaskDocument` from requirement 3. Two gauges exist from part 1: `vault_api_archive_unreadable_pages{vault}` and `vault_api_archive_nonterminal_pages{vault}`.
- No new configuration and no dependency on a new `vault-cli` release.
- The git-rest client can delete a file at a vault-relative path through `DELETE /api/v1/files/{path}` (the existing git-rest delete route); the write call stays. Both calls use the existing gateway secret and initiator header.
- A move-back is two git-rest calls (write live, delete archive); the write comes first so a failure never loses the page; the best-effort sweep of requirement 4 follows. Between the two calls both files exist and the live copy wins lookups.
- Archive layout matching is exact: `<tasks_dir>/archive/` followed by three numeric segments `YYYY/MM/DD`, then a safe base name ending `.md`. Anything else under `tasks_dir` is ignored.
- The archive scan and the lookup table come from prompt 1; do not change the live task path or the list shape.
- Lock fields (`lock_*`) are not read or written here; archive entries hold no lock fields and the lock routes (`pkg/handler/lock.go`) keep resolving live rows only.
- Tests use throwaway vaults in a temp folder and a real git repository, never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega (plain `testing` is acceptable for the named top-level tests the spec requires, as in requirement 5).
- Keep new functions under the `.golangci.yml` funlen 80 / gocognit 20 limits.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` — must pass.

Run `go test -mod=mod -race ./pkg/handler -run '^TestArchiveMoveRacesReopenLeavesOneCopy$' -count=1 -v` — must pass, print the interleaving names and contain `--- PASS: TestArchiveMoveRacesReopenLeavesOneCopy`.

Run `go test -mod=mod ./pkg/handler -run '^TestArchivedReopenFromAnotherClusterIsHealed$' -count=1 -v` — must pass, contain `--- PASS: TestArchivedReopenFromAnotherClusterIsHealed` and log the `find` count, the live path and the gauge readings.

Run `go test -mod=mod ./pkg/gitrest -run TestGitRest -ginkgo.focus=Archive -ginkgo.fail-on-empty -ginkgo.v` — must report at least one spec passed.

Run `go test -mod=mod ./pkg/handler -run TestHandler -ginkgo.focus='Archive move-back' -ginkgo.fail-on-empty -ginkgo.v` — must report at least one spec passed and list the archive move-back cases.
</verification>
