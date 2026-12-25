---
status: completed
spec: [004-archive-task-writes]
summary: 'Verified the archive write-side implementation already present at HEAD: git-rest DeleteFile/ListFiles, widened indexing and local writers, archived create/reopen/heal and move-back with stale-index sweep, plus all required Ginkgo and top-level race/heal tests; make precommit passes with 0 lint issues and all targeted verifications pass.'
execution_id: 0f442755-31cc-5a31-a46b-329a129c5272-exec-008-spec-004-archive-writes
dark-factory-version: dev
created: "2026-12-25T08:30:00Z"
queued: "2026-12-25T08:39:06Z"
started: "2026-12-25T08:43:06Z"
completed: "2026-12-25T08:46:29Z"
branch: dark-factory/archive-task-writes
task: 0f442755-31cc-5a31-a46b-329a129c5272
---

# Archive write side: reopen, move-back, heal, race sweep and git-rest delete/list

<summary>
- A create for a task whose page already lives in the archive is refused with a conflict that names the archived path and writes nothing.
- A reopen of a finished archived task writes the live page with the reopened content, deletes the archived copy, and answers success, leaving exactly one file.
- An archived page that was reopened elsewhere and ended up in the archive is healed back to the live folder by its first write or reopen.
- Every write to an archived task (patch, body replace, status, phase, approve, readdress, field delete, answer) moves the page back to the live folder before it is written, and the response names the live path.
- A failed delete after a successful live write answers 500 naming the archived path, and the next write removes the leftover copy.
- A concurrent archive move and reopen ends with exactly one live file carrying the reopened content, even when the index is stale.
- The git-rest client can delete a file and list files using the same gateway headers as a write, and the local and indexing writers support the same operations.
- A move-back is two git-rest calls (write live, then delete archive), so a failure never loses the page.
</summary>

<objective>
Make every write that reaches an archived task safe: a create that would duplicate an archived page is refused with 409 naming the archived path, a reopen or any write moves the page back into the live tasks folder first (write live, then delete archive), an archived non-terminal page is healed back, and the move-back survives a stale index and a race with the cleanup runner's move — so a finished task is never silently duplicated and never rewritten inside `archive/`.
</objective>

<context>
Read `docs/dod.md` and `.golangci.yml` for project conventions (there is no repo-root `CLAUDE.md`).

Repo facts verified at HEAD for this work:
- `pkg/gitrest/client.go` currently defines `Client` with only `WriteFile`, the `client` struct (`baseURL`, `gatewaySecret`, `httpClient`, `health`), `WriteFile`, `encodePath`, `NewClient`, `WithHealth`, `StatusError{StatusCode int; Body string}`, `HeaderGatewaySecret`, `HeaderGatewayInitator`, `Initiator`. `pkg/gitrest/refs.go` has `func (c *client) newRequest(ctx context.Context, method, target string, body []byte) (*http.Request, error)` (sets both gateway headers) and `func (c *client) do(ctx, request, answer, message) error` — `do` maps any 409 to `ErrClaimConflict`, so it must NOT be used for delete/list.
- git-rest's file list route is `GET /api/v1/files/?glob=<pattern>` and answers a JSON array of vault-relative paths. Its glob is matched with Go `filepath.Match` against the full path, where `*` does not cross `/`, so `<tasksDir>/archive/*/*/*/*.md` is valid and the glob must be URL-escaped because the tasks dir name contains a space.
- git-rest's delete route is `DELETE /api/v1/files/{path}` and answers 200 `{"ok":true}`, or 404 when the file is missing; a 404 delete means "already gone" and is a success for move-back and sweep.
- `pkg/gitrest/client_test.go` uses an `httptest.Server` capturing `requestedAt` from `r.URL.EscapedPath()`, `secretSeen`, `initiatorSeen`, `bodySeen`, `status`; the suite entry point is `TestGitRest`.
- `pkg/indexing_writer.go`: `NewIndexingWriter(inner FileWriter, index *Index, clock libtime.CurrentDateTime) FileWriter`, `indexingWriter` with `WriteFile`, `apply`, `kindOf`; `var _ FileWriter = &indexingWriter{}` and `var _ gitrest.Client = &indexingWriter{}`. `pkg/pull.go`'s `FileWriter` is separate (used by `ResolveDivergedPull`) and must stay WriteFile-only.
- `pkg/local_file_writer.go`: `NewLocalFileWriter(vaultPath string) FileWriter`, `localFileWriter`, `WriteFile`, `resolve` (containment check), `ErrWritePathInvalid`. `pkg/local_file_writer_test.go` declares `writer vaultapi.FileWriter` (a `gitrest.Client` value remains assignable to it because `gitrest.Client` includes `WriteFile`).
- `main.go`: `attachedWriters` returns `map[string]gitrest.Client` and wraps `vaultapi.NewLocalFileWriter(extra.cfg.VaultPath)` in `vaultapi.NewIndexingWriter(...)`; `fileWriter()` currently returns `vaultapi.FileWriter`; `writer := vaultapi.NewIndexingWriter(a.fileWriter(), index, libtime.NewCurrentDateTime())` is passed to `NewHandlerWithLocks` (expects `gitrest.Client`).
- Types implementing `gitrest.Client` that must keep compiling: production `client`, `indexingWriter`, `localFileWriter`; tests `fakeWriter` (`pkg/handler/write_test.go`), `diskWriter` (`pkg/handler/task_create_index_test.go`), `dailyNoteDiskWriter` (`pkg/handler/dailynote_test.go`), `committingWriter` (`pkg/handler/entity_events_test.go`). Test inner writers in `pkg/indexing_writer_test.go` (`diskWriter`, `refusedWriter`) must implement the widened `NewIndexingWriter` inner type. `pkg/pull_test.go` `pullWriter` and `pkg/pull_log_test.go` `countingWriter`/`failingWriter` implement only `FileWriter` and must remain unchanged.
- `pkg/archive.go` (spec 003) already provides `ArchiveState`, `ArchiveEntry` (including `SourceHead`), `parseArchivePath(tasksDir, rel) (dateDir, name, ok)`, `archivePath`, `archiveTasksDir`, `LookupArchivedTask(id) (ArchiveEntry, ArchiveState, bool)`, `GetArchivedTask`, `GetArchivedTaskByKey`, `ArchivedEntries`, `ArchivedPage(ctx, entry) (*domain.Page, error)`, `ArchivedTaskItem`, `ApplyArchiveEntryFields`, `ArchiveUnreadableCount`, `ArchiveNonTerminalCount`, `removeArchivePath(path)`, `upsertArchiveEntry(entry)`. `pkg/index.go` has `GetTask(id) (TaskItem, bool, string)`, `UpsertTask`, `RemoveTask(path)`, `Config()`.
- `pkg/handler/write.go`: `writeDeps` (index, store, vaultPath, tasksDir, goalsDir, topicsDir, vault, writer, clock, publisher, gatewaySecret, differ, docCache, lock); `document` (item, raw, frontmatter, changed, vault, writer, absPath, absStat, cleared, body, archived); `loadDocument`, `loadAttachedWriteDocument`, `loadReadDocument`, `loadAttachedDocument`, `archivedDocument`, `loadArchivedDocument`, `refuseArchivedWrite`, `resolveArchivedTaskItem`, `readDocument`, `persist`, `write`, `writeResponse{ID,Path,Status,Phase}`, `handlePatchPhase`, `handlePatchStatus`, `handleApprove`. `loadArchivedDocument` sets `archived: true` and reads the page via `index.ArchivedPage` / `resolveArchivedTaskItem`.
- `pkg/handler/task_content.go`: `TaskDocument{ID,Title,Frontmatter,Body,WikilinkTargets,Reopened}`; `createRequest{Title,Frontmatter,Body,Reopen}`; `reopenTerminal = "terminal"`; `handleCreateTask`, `answerOccupiedPath`, `occupantAtPath`, `reopenTerminalTask`, `prepareCreateFrontmatter`, `writeTaskExists`, `archivedOccupant`, `handlePatchTask`, `handlePutTaskContent`, `handleReaddressTask`, `readdressRefused`, `readdressArchivedOccupant`, `document.view()`.
- `pkg/handler/task_answer.go` `handlePatchTaskAnswers` and `pkg/handler/task_content.go` `handlePutTaskContent` write through `document.writer.WriteFile` directly; `handleDeleteField` (`pkg/handler/delete_field.go`) and PATCH/status/phase/approve/readdress go through `document.persist`.
- `pkg/handler/document_cache.go`: `evictDocument`, `evictDocumentPath`, `workingTreeDocumentAbsPath`; `writeWorkingTreeDocument` skips caching when `document.archived`.
- `pkg/handler/archive_test.go`: `archiveFixture`, `newArchiveFixture`, `newAttachedArchiveRouter`, `sharedArchiveMetrics`, `gatherGaugeValue`, `normalizedListBody`; existing specs asserting `archive_task_read_only` are `Describe("Archived task writes stay refused until the write side moves the page back")`, the attached-vault spec `It("serves an archived attached page and refuses an archived write")`, and `Describe("Archived write refusals and incomplete list answers")` -> `It("refuses PATCH answers on an archived task with 409 and writes nothing")`. `newAttachedArchiveRouter` currently assigns `vaultapi.NewLocalFileWriter(attachedRoot)` directly as the attached writer.
- `pkg/handler/entity_events_test.go` defines `gitRun` and `gitHead` in `package handler_test`; `pkg/handler/archive_refresh_test.go` defines a local `git` helper and real-git fixture pattern.

Lessons from spec 003's review rounds — follow these from the start:
- Resolve an archived entry and its `ArchiveState` together with `Index.LookupArchivedTask(id)`; never pair `ArchiveState()` with a separate `GetArchivedTask` call.
- Page-stat cache forgetting lives inside the existing removal functions (`removeArchivePath`, `RemoveTask`); never delete a page-stat map entry by hand.
- Check `ctx.Err()` at the top of every loop that walks files or pages (including local `ListFiles` walk and sweep filtering).
- Take time from the injected clock (`i.clock.Now().Time()` / `libtime.CurrentDateTime`); never `time.Now()` in production code.
- Linter limits: `.golangci.yml` gocognit 20, nestif, funlen 80 — extract helpers instead of nesting.
- Errors use `github.com/bborbe/errors` (`errors.Errorf`/`Wrapf`, never `fmt.Errorf`); exported items carry GoDoc; tests use Ginkgo v2 / Gomega (plain `testing` for the named top-level tests the spec requires); every new exported interface carries a `//counterfeiter:generate` directive (this prompt reuses `gitrest.Client` rather than adding one).

Coding plugin docs (in-container paths): `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`, `go-testing-guide.md`, `go-context-cancellation-in-loops.md`, `go-concurrency-patterns.md`, `go-time-injection.md`, `go-composition.md`.
</context>

<requirements>
1. git-rest client delete/list (`pkg/gitrest/client.go`):
   - Extend `Client` with GoDoc on each method:
     ```go
     type Client interface {
         WriteFile(ctx context.Context, path string, content []byte) error
         DeleteFile(ctx context.Context, path string) error
         ListFiles(ctx context.Context, glob string) ([]string, error)
     }
     ```
   - Implement `DeleteFile` on `*client`: `DELETE {baseURL}/api/v1/files/{encodePath(path)}`; set `HeaderGatewayInitator` to `Initiator` and `HeaderGatewaySecret` when non-empty; feed `c.health.Start("delete file")` with a deferred finish (same shape as `WriteFile`); return nil on 2xx, drain/close the body; return `errors.Wrap(ctx, &StatusError{StatusCode, Body}, "delete file through git-rest")` on any non-2xx.
   - Implement `ListFiles` on `*client`: `GET {baseURL}/api/v1/files/?glob=<url.QueryEscape(glob)>`; same headers and health (`"list files"`); decode a JSON array of vault-relative paths; return a wrapped `*StatusError` on any non-2xx. Document in the GoDoc that git-rest matches `glob` with Go `filepath.Match` against the full vault-relative path, so `*` does not cross `/` and one `*` per segment is required.
   - Build requests with `c.newRequest` (it sets both headers); do NOT call `c.do`: `do` maps 409 to `ErrClaimConflict`, while every non-2xx from delete/list (including 409) must surface as a wrapped `*StatusError`.
   - Add specs in `pkg/gitrest/client_test.go` whose full text contains `Archive`: delete escapes the path (`/api/v1/files/25%20Tasks/...`) and sends both headers; a non-2xx delete becomes `*StatusError` (verify 409 is a `*StatusError`, not `ErrClaimConflict`); list sends `glob=25+Tasks%2Farchive%2F%2A%2F%2A%2F%2A%2FBeta.md` for glob `25 Tasks/archive/*/*/*/Beta.md` and decodes the array; a non-2xx list becomes `*StatusError`.

2. Widen the writer types (`pkg/indexing_writer.go`, `pkg/local_file_writer.go`, `main.go`, test writers):
   - Change `NewIndexingWriter(inner gitrest.Client, index *Index, clock libtime.CurrentDateTime) gitrest.Client`; `indexingWriter.inner` is `gitrest.Client`. Keep `pkg/pull.go`'s `FileWriter` unchanged and keep `var _ FileWriter = &indexingWriter{}` and `var _ gitrest.Client = &indexingWriter{}`.
   - Implement `indexingWriter.DeleteFile(ctx, filePath) error`: call `inner.DeleteFile`. If it returns a `*StatusError` with `StatusCode == http.StatusNotFound`, treat it as already-deleted success; any other error is returned wrapped and applies nothing to the index. On success (including 404), apply under `context.WithoutCancel(ctx)`: if `parseArchivePath(i.index.cfg.TasksDir, filePath)` matches, call `i.index.removeArchivePath(filePath)`; else if `kindOf(filePath) == "task"`, call `i.index.RemoveTask(filePath)`; else no-op. `indexingWriter.ListFiles(ctx, glob)` delegates to `inner`.
   - Implement `DeleteFile` and `ListFiles` on `localFileWriter`; change `NewLocalFileWriter(vaultPath string) gitrest.Client`. `DeleteFile` resolves the path with the existing `resolve` containment check, removes it, and returns a wrapped `*gitrest.StatusError{StatusCode: http.StatusNotFound, Body: ...}` when the file is absent; other errors are wrapped with `github.com/bborbe/errors`. `ListFiles` walks the vault root, checks `ctx.Err()` in the walk callback, returns sorted vault-relative forward-slash paths matching `filepath.Match(glob, relPath)` (same semantics as git-rest), and wraps walk errors.
   - Update `main.go`: `fileWriter()` returns `gitrest.Client`, and all call sites (`attachedWriters`, `NewIndexingWriter`, `NewHandlerWithLocks`) compile with the widened types. Keep `pkg/local_file_writer_test.go`'s `writer vaultapi.FileWriter` variable unchanged — a `gitrest.Client` value remains assignable to it because `gitrest.Client` includes `WriteFile`.
   - Update every type implementing `gitrest.Client` or the widened inner writer so the whole suite compiles: `fakeWriter` (`pkg/handler/write_test.go`) — add `DeleteFile`/`ListFiles` and recording fields (e.g., `deletes []string`, `files []string`, `deleteErr error`, `listErr error`); `diskWriter` (`pkg/handler/task_create_index_test.go`), `dailyNoteDiskWriter` (`pkg/handler/dailynote_test.go`), `committingWriter` (`pkg/handler/entity_events_test.go`) — implement delete/list over their repo/root (delete removes the file; list walks and matches the glob); `pkg/indexing_writer_test.go` `diskWriter`/`refusedWriter` — add `DeleteFile`/`ListFiles`.
   - Add specs in `pkg/indexing_writer_test.go` for `DeleteFile` (archive path drops the archive entry; live task path removes the task row; a path that is neither is a no-op; an inner 404 still drops the archive entry; another inner error applies nothing) and `ListFiles` delegation; add specs in `pkg/local_file_writer_test.go` for `DeleteFile` (removes file; missing returns `*gitrest.StatusError` with 404; containment refusal) and `ListFiles` (glob matches expected vault-relative paths, sorted).

3. Export the archive path matcher (`pkg/archive.go`):
   - Add, with GoDoc, `func ParseArchivePath(tasksDir, rel string) (dateDir, name string, ok bool)` delegating to `parseArchivePath`, so the handler's stale-index sweep uses the one layout rule instead of duplicating it.

4. Create/reopen against an archived occupant (`pkg/handler/task_content.go`):
   - Keep the existing live-path occupancy branch (`answerOccupiedPath`) and archive-readiness guards (`archiveReadyForVault`, `writeArchiveMiss`) unchanged.
   - When the live path is free and the archive is `ArchiveReady`, resolve an archived occupant by request title/slug (`deps.index.LookupArchivedTask(title)`) and, when `request.Frontmatter` carries `task_identifier`, also by that identifier. If the supplied identifier resolves to a different archived entry than the one matched by title, refuse 409 `task_exists` naming that entry's archived path.
   - For the resolved archived occupant, apply exactly:
     - `Unreadable` -> 409 `task_exists` naming the archived path (`writeTaskExists` with `archivedOccupant`); write nothing.
     - Readable terminal AND `request.Reopen == reopenTerminal` -> reopen: inherit `entry.TaskIdentifier` into the request frontmatter when the request omits `task_identifier`; call `prepareCreateFrontmatter` with the archived path exempted (the exemption parameter described below in this requirement); render and write the live page at `<tasksDir>/<request title>.md` with `deps.writer.WriteFile`; delete the archived path with `deps.writer.DeleteFile`; run the sweep in requirement 6; answer 200 with `reopened: true` and `path` set to the live path. A live-write failure -> 502 `git_rest_failed` and nothing deleted; a delete failure after a successful live write -> 500 `{"error":"archive_move_failed","archived_path":"<archived path>"}`.
     - Readable terminal WITHOUT `reopen: "terminal"` -> 409 `task_exists` naming the archived path; write nothing.
     - Readable non-terminal AND `request.Reopen == reopenTerminal` -> heal: read the archived content with `deps.index.ArchivedPage(ctx, entry)` (read failure -> 500 `read_failed` naming the archived path), write that content to the live path `<tasksDir>/<entry.Title>.md` with `deps.writer.WriteFile`, delete the archived path with `deps.writer.DeleteFile`, run the sweep in requirement 6, then answer 409 `task_exists` naming the now-live path and the entry's non-terminal status (and `task_identifier` when non-empty). A live-write failure -> 502 `git_rest_failed` and nothing changed; a delete failure -> 500 `archive_move_failed` naming the archived path.
     - Readable non-terminal WITHOUT `reopen: "terminal"` -> 409 `task_exists` naming the archived path; write nothing.
     - No archived occupant -> existing create path (201).
   - `prepareCreateFrontmatter` (add a parameter for the archived path being reopened/healed, e.g. `exemptArchivePath string`; pass `""` from the ordinary create path and from live-occupant `reopenTerminalTask`):
     - Keep the archive-readiness guard (`archiveReadyForIdentifierWrite`) and the live collision guard.
     - When a supplied `task_identifier` matches an archived entry (including an unreadable entry's `Raw`): if `entry.Path != exemptArchivePath`, answer 409 `task_exists` naming `entry.Path`; if `entry.Path == exemptArchivePath`, allow only when no OTHER archived entry (scan `ArchivedEntries()` for the same identifier or an unreadable entry whose raw frontmatter carries it, with a different `Path`) holds that identifier — if another does, answer 409 `task_exists` naming that other archived path. Only the entry being reopened/healed is exempt, never every entry sharing the identifier.
   - Re-address to a name matching an archived entry stays refused 409 `task_exists` naming the archived path (`readdressRefused` / `readdressArchivedOccupant`); a re-address to a free name on an archived task proceeds through the move-back in requirement 5.

5. Move-back before any write (`pkg/handler/write.go`, `pkg/handler/task_content.go`, `pkg/handler/task_answer.go`):
   - Remove `refuseArchivedWrite` and every call (`persist`, `handlePutTaskContent`, `handlePatchTaskAnswers`). Update the existing specs that assert `archive_task_read_only` to the new move-back behavior.
   - Extend `document` with the page's vault path, tasks dir and live target path (e.g. `vaultPath`, `tasksDir`, `livePath string`). Set `vaultPath`/`tasksDir` in `readDocument`; set them in `loadArchivedDocument` from `vaultPath` and `index.Config().TasksDir`, with `livePath = path.Join(tasksDir, entry.Title+".md")`.
   - Add one shared move-back helper on `*document` (for example `func (d *document) moveArchivedPageBack(ctx context.Context, w http.ResponseWriter, deps writeDeps, content []byte) bool`) used by `persist`, `handlePutTaskContent` and `handlePatchTaskAnswers` when `d.archived`:
     - First call `d.writer.WriteFile(ctx, d.livePath, content)`. On error answer 502 `git_rest_failed` naming the live path; nothing deleted; the page stays archived.
     - Then call `d.writer.DeleteFile(ctx, d.item.Path)` (the archived path). A 404 `*StatusError` counts as success. Any other error answers 500 `{"error":"archive_move_failed","archived_path":"<archived path>"}`; the live copy holds the new content.
     - On success update `d.item.Path = d.livePath`, `d.archived = false`, set `d.absPath = workingTreeDocumentAbsPath(d.vaultPath, d.livePath)` and refresh/clear `d.absStat`; evict the document cache entry for the id and both the old archived path and the new live path (`evictDocument`, `evictDocumentPath`).
     - Do not write twice: the move-back's live write carries the rendered/replaced content, so a write to an archived task is exactly two git-rest calls (write live, delete archive).
     - A non-archived document keeps writing `d.item.Path` as today.
     - After a successful move-back, run the sweep in requirement 6.
   - This covers every id-addressed write: PATCH, PUT content, PATCH status, PATCH phase, POST approve, POST readdress, PATCH answers, DELETE fields. The two routes that call `document.writer.WriteFile` directly (`handlePutTaskContent`, `handlePatchTaskAnswers`) must go through the same move-back helper.
   - Responses name the live path: `writeResponse.Path` already uses `d.item.Path`; add an optional additive `Path string \`json:"path,omitempty"\`` to `TaskDocument`, populate it in `document.view()` from `d.item.Path`, and set it in the create/reopen `TaskDocument` literals so PATCH/PUT/GET responses carry the live path after a move-back.
   - Also run the sweep after every successful reopen response (live-occupant reopen in `reopenTerminalTask` and archived reopen in requirement 4) even when no archived entry was found in the index; see requirement 6.

6. Stale-index sweep and race safety (`pkg/handler` — e.g. new file `pkg/handler/archive_write.go`):
   - Add a shared sweep helper (no HTTP response writes; logs warnings), for example:
     ```go
     func sweepStaleArchiveCopies(
         ctx context.Context,
         writer gitrest.Client,
         store storage.PageStorage,
         vaultPath, tasksDir, title, identifier string,
     )
     ```
   - Call it with the document's/request's writer, vault path and tasks dir (attached vaults included) on three triggers:
     - Every successful reopen response (live or archived; force the tree read even when the index's archive lookup missed, so a stale index cannot leave an archive copy behind).
     - Every successful move-back / heal (force the tree read after the delete succeeds).
     - Any successful write to a live task page when the index still holds a matching archive entry: check `deps.index.LookupArchivedTask(title)` and/or `LookupArchivedTask(identifier)` under the one read lock and only call the sweep when the state is `ArchiveReady` and an entry matches; otherwise return without calling `ListFiles` so the common no-archive path costs nothing. This runs for every task write.
   - In the sweep:
     - Return immediately if `writer == nil` or `title == ""` or `identifier == ""` (log at Warning when a copy might exist but the live identifier is empty, and delete nothing).
     - Call `writer.ListFiles(ctx, tasksDir + "/archive/*/*/*/*.md")` using the static glob (URL-escaped by the client; never build a glob from the caller-controlled title).
     - A `ListFiles` failure: log `glog.Warningf` naming the page title/path and the sweep error and return; the write still answers success and the next write retries.
     - Delete only returned paths that satisfy ALL: `vaultapi.ParseArchivePath(tasksDir, p)` matches (exact canonical archive layout) and its returned `name` equals `title` exactly; read the archived copy's `task_identifier` from the working tree with `store.ReadPage(ctx, vaultPath, dateDir, name)` (or the same page storage) and require it non-empty and equal to `identifier`; if either side is empty or the copy cannot be read/parsed, skip the path and log `glog.Warningf` naming it (never delete an unidentified copy). Matching title alone is not enough.
     - Call `writer.DeleteFile(ctx, p)` on each qualifying path; a `*StatusError` with 404 counts as success; any other delete error is logged at Warning and the loop continues; the write still answers success.
     - Never delete before the live write has succeeded: a failed live write deletes nothing.
   - This satisfies AC2 interleaving (a): a cleanup move commits first while the index is stale; the reopen writes the live page, the forced sweep lists the archive tree through git-rest (not the index) and deletes the matching archive copy.

7. Tests (Ginkgo v2 / Gomega plus the named top-level Go tests):
   - AC1 Ginkgo spec in `pkg/handler` whose full text contains `Archive move-back`:
     - Fixture with live `25 Tasks/Alpha.md` and archived `25 Tasks/archive/2026/12/01/Beta.md` (`status: completed`, `task_identifier: 11111111-2222-3333-4444-555555555555`), wired with an indexing writer over a local file writer so writes/deletes land on disk and update the index, real shared metrics, and a pinned clock.
     - `POST /api/v1/tasks` with `{"title":"Beta","reopen":"terminal","frontmatter":{"status":"in_progress","phase":"execution"},"body":"reopened"}` -> 200 with `reopened: true`; `25 Tasks/Beta.md` exists with the new body; `25 Tasks/archive/2026/12/01/Beta.md` does not exist; `find <vault> -name 'Beta.md'` prints exactly one line, the live path. Log the find count, the live path and the absent archive path.
     - Without `reopen` the same POST -> 409 `task_exists` naming the archived path and writes nothing.
     - `PATCH /api/v1/tasks/{id}`, `PUT …/content`, `PATCH …/status` and `POST …/approve` on archived tasks each leave exactly one file, the live path, and the response names the live path. Use archived fixtures in states those routes allow (e.g. archived `status: next`, `phase: todo` for approve; `next -> in_progress` for status). The test must fail if the move-back step is removed (the archive file would remain).
     - Write-succeeds-delete-fails: a writer whose `DeleteFile` fails -> 500 `archive_move_failed` with `archived_path` naming the archived path; the live copy holds the new content; the next write removes the leftover and succeeds.
     - Move-back write failure: `WriteFile` fails -> 502 `git_rest_failed`, nothing deleted, the page stays archived at its archive path.
     - Sweep `ListFiles` failure: a reopen whose `ListFiles` returns an error answers 200 with the reopened document and the page live; the archive copy (if any) is left for the next write; assert a Warning log line if a package-level log var is used for capture.
     - Sweep safety rules: a leftover archive copy with the same title and the same `task_identifier` is deleted by a plain live write; a same-title copy with a different `task_identifier` stays; a copy with no identifier (either side) stays and logs; a failed live write deletes nothing; a 404 from `DeleteFile` is treated as success.
     - Update the existing refusal specs (`Archived task writes stay refused...`, the attached-vault archived write spec, and the PATCH-answers refusal spec) to expect move-back instead of 409 `archive_task_read_only`; wrap the attached writer in `newAttachedArchiveRouter` with `vaultapi.NewIndexingWriter(vaultapi.NewLocalFileWriter(attachedRoot), attached, clock)` so the attached index updates.
   - `pkg/handler` top-level Go test `func TestArchiveMoveRacesReopenLeavesOneCopy(t *testing.T)` (real git vault fixture plus a git-rest stub implementing `gitrest.Client` that writes/deletes and commits in the repo and serves `ListFiles` from the repo's files):
     - Interleaving (a): build the index before the move (stale: live row, no archive entry), then commit the cleanup move (remove the live file and add `25 Tasks/archive/2026/12/01/<name>.md`), then drive the reopen through vault-api with `reopen: "terminal"` and the archived page's `task_identifier` so the sweep identifier check matches. After the response, `find <vault> -path '*<name>.md'` prints exactly one line, the live path with the reopened content.
     - Interleaving (b): the reopen commits first (live page with non-terminal reopened content); the modelled cleanup move re-checks terminal status and skips the now non-terminal page. After it, `find <vault> -path '*<name>.md'` prints exactly one line, the live path with the reopened content.
     - Log both interleaving names; must pass under `-race`.
   - `pkg/handler` top-level Go test `func TestArchivedReopenFromAnotherClusterIsHealed(t *testing.T)`:
     - Two real git clones of one vault; clone A commits the cleanup move `25 Tasks/Delta.md` -> `25 Tasks/archive/2026/12/01/Delta.md`; clone B, on the old head, reopens `Delta` (`status: in_progress`) and pushes; the merge carries B's edit into the archive copy so the page exists only at the archive path with a non-terminal status.
     - Drive vault-api against that vault (indexing writer over local writer, shared metrics): before any write, `GET /api/v1/tasks?status=in_progress` contains `Delta` with its archived path and `vault_api_archive_nonterminal_pages{vault}` reads 1, and `GET /api/v1/tasks/Delta` returns 200 with the reopened content; a `PATCH /api/v1/tasks/Delta` (or `POST /api/v1/tasks` with `reopen: "terminal"`) moves the page back; afterwards `find <vault> -name 'Delta.md'` prints exactly one line, the live path with the reopened content, the archive path is gone, the gauge reads 0, and a second write on the task succeeds.
     - Log the find count, the live path and the gauge readings.
   - Keep all existing tests passing; run the full suite via `<verification>`.
8. Before finishing: re-run `<verification>` and confirm it passes; walk acceptance criteria AC1, AC2 and AC3 and Desired Behaviors 1, 2 and 3 against the change; verify every failure-mode row in the spec's Failure Modes table is covered (create without reopen, reopen terminal, reopen non-terminal, write to archived, delete failure, git-rest unavailable, race, plus the sweep safety rules).
</requirements>

<constraints>
- The live task path is untouched: the live task rows, the list encoder, the list cache and the list response shape keep their current behaviour and memory profile. The memory-footprint goal's merged functions stay intact.
- The lock projection stays intact: a task row is projected through the existing `taskItem`; archive entries hold no lock fields; the lock routes (`pkg/handler/lock.go`) keep resolving live rows only.
- No new HTTP route and no new request parameter; the only new error responses are the 500 `{"error":"archive_move_failed","archived_path":"<path>"}` body on a failed move-back delete and the existing 409 `task_exists` / 422 `invalid_frontmatter` bodies naming an archived path (plus the additive optional `path` field on `TaskDocument`). Two gauges exist from part 1: `vault_api_archive_unreadable_pages{vault}` and `vault_api_archive_nonterminal_pages{vault}`.
- No new configuration and no dependency on a new `vault-cli` release.
- Archive layout matching is exact: `<tasks_dir>/archive/` followed by three numeric segments `YYYY/MM/DD`, then a safe base name ending `.md`. Anything else under `tasks_dir` is ignored. Use `ParseArchivePath` in the handler sweep; never build a glob from a caller-controlled title.
- Security / abuse: the archive scan and the stale-index sweep match only the exact archive shape inside the vault root; a request value never becomes a filesystem path without the existing containment and safe-base-name rules; the delete and list calls to git-rest use the same gateway secret and initiator header as `WriteFile`; validate the archive path shape (numeric date segments, safe base name), the status value, and the live-vs-archive distinction on every write so a write cannot land in `archive/` or create a duplicate page.
- The git-rest client can delete a file at a vault-relative path through `DELETE /api/v1/files/{path}` and list files through `GET /api/v1/files/?glob=`; both use the existing gateway secret and initiator header.
- A move-back is exactly two git-rest calls (write live, delete archive); the write comes first so a failure never loses the page. Between the two calls both files exist and the live copy wins lookups. The stale-index sweep is additional best-effort work after a successful write.
- Tests use throwaway vaults in a temp folder and a real git repository (or the existing git fixture helpers), never a real vault.
- Every new exported type and method carries GoDoc; errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega (plain `testing` is acceptable for the named top-level tests the spec requires).
- Keep new functions under the `.golangci.yml` funlen 80 / gocognit 20 limits.
- README and CHANGELOG updates belong to prompt 2; do not edit them here.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run `make precommit` — must pass.

Run `go test -mod=mod -race ./pkg/... -run TestArchiveMoveRacesReopen -count=1 -v` — must pass, print the interleaving names, and contain `--- PASS: TestArchiveMoveRacesReopenLeavesOneCopy`.

Run `go test -mod=mod ./pkg/... -run TestArchivedReopenFromAnotherClusterIsHealed -count=1 -v` — must pass, contain `--- PASS: TestArchivedReopenFromAnotherClusterIsHealed`, and log the find count, live path and gauge readings.

Run `go test -mod=mod ./pkg/gitrest -run TestGitRest -ginkgo.focus=Archive -ginkgo.fail-on-empty -ginkgo.v` — must report at least one spec passed.

Run `go test -mod=mod ./pkg/handler -run TestHandler -ginkgo.focus='Archive move-back' -ginkgo.fail-on-empty -ginkgo.v` — must report at least one spec passed and list the archive move-back cases.
</verification>
