---
status: completed
spec: [002-task-file-lock]
summary: Projected the five lock fields onto indexed task rows only when enabled, served GET /api/v1/locks from the primary index with fail-closed liveness and envelope metadata, persisted the lock setting in snapshots, and added full tests, golden output, README and CHANGELOG updates.
execution_id: 81be29ac-6305-5f00-ad95-836521a8307f-exec-004-spec-002-lock-list
dark-factory-version: dev
created: "2026-12-23T22:45:00Z"
queued: "2026-12-23T21:39:09Z"
started: "2026-12-24T09:34:56Z"
completed: "2026-12-24T09:46:18Z"
---

# Live-lock list and index lock projection

<summary>
- When the lock feature is enabled, indexed task rows carry the five lock fields; when disabled they carry none and task list output is identical to before.
- A new endpoint lists every live lock with its task, holder, expiry and keys, served from the primary index with no git-rest call and no per-request disk read.
- A lock counts as live on the service's injected clock with the same two-minute margin git-rest uses; an absent or unparseable expiry counts as live so a broken value is never read as free.
- The list envelope names the vault, the indexed commit, the index age and the instant the data is based on.
- Listed rows are sorted by path and carry an empty key list rather than null.
- A persisted index written with the feature on is never reused with it off (and vice versa), because the snapshot header carries the setting.
- A page whose frontmatter fails to parse but still carries lock fields appears in the list from a line scan, never vanishing silently.
- Existing task list output and tests are unchanged when the feature is off.
</summary>

<objective>
Project the five lock fields onto indexed task rows only while the feature is enabled and serve `GET /api/v1/locks` from the primary index with `items`, `total`, `vault`, `head`, `index_age_seconds` and `as_of`, applying git-rest's 2-minute fail-closed liveness rule on vault-api's injected clock.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/002-task-file-lock.md` — Desired Behavior 1, 7, Constraints, Failure Modes, Security / Abuse, AC3, AC4.
- `prompts/003-spec-002-lock-handlers.md` and `pkg/handler/lock.go` — `LockDeps`, `NewHandlerWithLocks`, `registerLockRoutes`, `writeLockError`, structured error codes.
- `pkg/model.go` — `TaskItem` (fields with `omitempty`), `ListResponse[T]`.
- `pkg/index.go` — `Config`, `Index` (`tasks`, `verifiedAt`, `head`, `cfg`), `NewIndex`, `taskItem`, `applyTaskRecordAndSweepFields`, `GetTask`, `Head()`, `VaultName()`, `nonNilStrings`, `Verify`; the degraded-page path `degradedTaskItem`, `degradedTaskItemFromContent` and `scanFrontmatterFields` (the line scanner used when YAML parsing fails). Note: `ageSeconds` uses the wall clock, not the injected clock — do not reuse it for `index_age_seconds`.
- `pkg/index_snapshot.go` — `IndexSnapshotHeader`, `ExportSnapshot`, `ValidateSnapshotHeader`, `ErrSnapshotRejected`, `IsSnapshotRejected`.
- `pkg/index_snapshot_store.go` — `NewFileIndexSnapshotStore`, `IndexSnapshotStore` (`Save`, `Load`, `Remove`) — the gob-encoded persistence path the round-trip test must exercise.
- `pkg/handler/handler.go` — `registerLockRoutes` call site in `registerAPIRoutes`, `writeJSON`.
- `pkg/handler/write.go` — `writeDeps` (`index`, `clock`, `tasksDir`).
- `pkg/handler/write_test.go` and `pkg/handler/task_projection_test.go` — fixture vault + router pattern (temp vault, `storage.PageStorage`, `index.Build`, `handler.NewHandler`).
- `pkg/index_test.go` and `pkg/index_snapshot_test.go` — index build and snapshot-header test patterns.
- `pkg/build_peak_allocation_test.go` — `TestBuildPeakAllocation` must still pass unchanged.
- `main.go` — `boot`'s primary `vaultapi.Config` and `attachedVaults`'s attached `vaultapi.Config`.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-json-error-handler-guide.md`
</context>

<requirements>

## 0. Golden file before any change

0.1 Before editing `pkg/model.go` or `pkg/index.go`, generate `pkg/handler/testdata/lock-off-task-list.json` from the current (pre-change) task list output: a fixture vault whose one task file (`25 Tasks/Alpha.md`) carries frontmatter including the five `lock_*` fields (plus `status: in_progress`, `phase: execution`), with file mtimes pinned via `os.Chtimes` so `updated_at` is deterministic; run the fixture through the current router (`handler.NewHandler`) at `GET /api/v1/tasks` with secret `test-secret` and a fixed injected clock, and save the response JSON with `index_age_seconds` normalised to `0` into `pkg/handler/testdata/lock-off-task-list.json`. This file is the pre-change golden (the task-list output is unchanged by prompt 2). Keep the fixture helper in `pkg/handler/lock_test.go` so the AC4 test below regenerates the same fixture.

## 1. Lock fields and liveness rule — new file `pkg/lock.go`

1.1 Add the liveness rule and the degraded-page list scanner in package `vaultapi` (`pkg/lock.go`):

```go
// LockSkewMargin is the constant skew margin S that absorbs clock skew between
// clusters: a lock is live while lock_valid_until + LockSkewMargin >= now.
// It matches git-rest's own 2-minute margin.
const LockSkewMargin = 2 * time.Minute

// LockLive reports whether a lock with the given lock_id and lock_valid_until is
// live at now on vault-api's clock. A lock with an empty lock_id is not live. A
// lock_valid_until that is empty or unparseable counts as live (fail closed).
// Otherwise the lock is live while lock_valid_until + LockSkewMargin >= now.
func LockLive(lockID string, lockValidUntil string, now time.Time) bool

// scanFrontmatterList returns the entries of a top-level YAML list field (the
// indented `- value` lines following `key:` inside the frontmatter block) for
// pages the YAML parser rejected. Values keep their scalar form with surrounding
// quotes trimmed. Returns an empty non-nil slice when the key is absent.
func scanFrontmatterList(content string, key string) []string
```

Do not add a `LockFields` struct — nothing consumes it (`TaskItem` and `LockItem` carry the five fields directly).

1.2 `LockLive` exact semantics: `lockID == ""` → false; `lockValidUntil == ""` → true; `time.Parse(time.RFC3339, lockValidUntil)` error → true; parsed instant `until.Add(LockSkewMargin)` is before `now` → false, otherwise true (so exactly `until + S == now` is live).

## 2. Model additions — `pkg/model.go`

2.1 Add five fields to `TaskItem`, all `omitempty` so a zero value emits no key:

```go
LockCluster    string   `json:"lock_cluster,omitempty"`
LockJob        string   `json:"lock_job,omitempty"`
LockID         string   `json:"lock_id,omitempty"`
LockValidUntil string   `json:"lock_valid_until,omitempty"`
LockKeys       []string `json:"lock_keys,omitempty"`
```

2.2 Add the live-lock list item type:

```go
// LockItem is one live lock as GET /api/v1/locks reports it. LockKeys is always
// non-nil so an unlocked-key list serialises as [] rather than null.
type LockItem struct {
    TaskID         string   `json:"task_id"`
    Title          string   `json:"title"`
    Path           string   `json:"path"`
    LockCluster    string   `json:"lock_cluster"`
    LockJob        string   `json:"lock_job"`
    LockID         string   `json:"lock_id"`
    LockValidUntil string   `json:"lock_valid_until"`
    LockKeys       []string `json:"lock_keys"`
}
```

## 3. Index setting, projection and accessors — `pkg/index.go`

3.1 Add `LockEnabled bool` to `Config` (GoDoc: when true, the five lock fields are projected onto task rows and the lock-list accessor serves them; false projects nothing).

3.2 Populate the five lock fields in `taskItem` ONLY when `i.cfg.LockEnabled`, from the parsed task frontmatter: `task.GetString("lock_cluster")`, `task.GetString("lock_job")`, `task.GetString("lock_id")`, `task.GetString("lock_valid_until")`, and `nonNilStrings(task.GetStringSlice("lock_keys"))` (the `nonNilStrings` helper already in `pkg/index.go`). Extract this into a small helper (e.g. `func (i *Index) applyLockFields(item *TaskItem, task *domain.Task)` in `pkg/lock.go`) called from `taskItem`, so `taskItem` stays under the `funlen` 80-line lint limit. When disabled, leave all five zero.

3.2a A degraded page (unparseable YAML, built by `degradedTaskItemFromContent`) must not vanish silently from the list: when `i.cfg.LockEnabled`, populate the same five fields there from the line scan — `fields["lock_cluster"]`, `fields["lock_job"]`, `fields["lock_id"]`, `fields["lock_valid_until"]` (from `scanFrontmatterFields`) and `scanFrontmatterList(content, "lock_keys")` — so a degraded page carrying a live `lock_id` appears in `LiveLocks` / `GET /api/v1/locks` with the values the line scan can read, and `LockLive` treats an absent/unparseable `lock_valid_until` as live. When disabled, leave all five zero as before.

3.3 Add the accessors:

```go
// LiveLocks returns the primary index's live lock rows at now, sorted by path.
// Only rows whose lock_id is non-empty are considered; a row whose
// lock_valid_until is absent or unparseable is live (fail closed). lock_keys is
// always non-nil. It reads only this index's own task slice — never attached
// vaults, git-rest or disk.
func (i *Index) LiveLocks(now time.Time) []LockItem

// LastConfirmed returns the instant the index was last confirmed to match the
// working tree — the instant index_age_seconds counts from. Zero before the
// first build.
func (i *Index) LastConfirmed() time.Time
```

`LiveLocks` reads `i.tasks` under `i.mu.RLock()`, builds `make([]LockItem, 0, ...)` (never nil), includes a row when `LockLive(task.LockID, task.LockValidUntil, now)` is true, sets `TaskID: task.ID`, `Title: task.Title`, `Path: task.Path`, the five lock values, `LockKeys` copied to a non-nil slice (empty slice when absent), and sorts by `Path`. `LastConfirmed` returns `i.verifiedAt` under `i.mu.RLock()`.

## 4. Snapshot identity — `pkg/index_snapshot.go`

4.1 Add `LockEnabled bool` to `IndexSnapshotHeader`.

4.2 In `ExportSnapshot`, set `LockEnabled: i.cfg.LockEnabled`.

4.3 In `ValidateSnapshotHeader`, reject when `header.LockEnabled != i.cfg.LockEnabled`, wrapping `ErrSnapshotRejected` and naming the lock setting (same `reject(...)` style as the config-identity case), so a snapshot written with the flag on is never reused with it off and vice versa.

## 5. Main wiring — `main.go`

5.1 In `(a *application) boot`, add `LockEnabled: a.LockEnabled` to the primary `vaultapi.Config` passed to `vaultapi.NewIndex` (the `LockEnabled` field and `--lock-enabled` flag are added by prompt 2; if the field is absent, add it to the `application` struct and wire the flag as prompt 2 does for the handler).

5.2 In `attachedVaults`, add `LockEnabled: a.LockEnabled` to the attached `vaultapi.Config` (same flag; the lock list itself remains primary-only).

## 6. List route and handler — `pkg/handler/lock.go`, `pkg/handler/handler.go`

6.1 In `registerLockRoutes` (registered only when `deps.lock.Enabled && deps.lock.Client != nil`), add:

```go
api.Path("/locks").Methods(http.MethodGet).HandlerFunc(handleListLocks(deps.index, deps.clock))
```

6.2 Add the response type in `pkg/handler/lock.go`:

```go
// LockListResponse is the body of GET /api/v1/locks.
type LockListResponse struct {
    Items           []vaultapi.LockItem `json:"items"`
    Total           int                 `json:"total"`
    Vault           string              `json:"vault"`
    Head            string              `json:"head"`
    IndexAgeSeconds int64               `json:"index_age_seconds"`
    AsOf            string              `json:"as_of"`
}
```

6.3 `handleListLocks(index *vaultapi.Index, clock libtime.CurrentDateTime) http.HandlerFunc`:
- `now := clock.Now().Time()`
- `items := index.LiveLocks(now)` (ensure the response `items` is `[]`, not `null`)
- `asOf := index.LastConfirmed()`
- `age := int64(now.Sub(asOf).Seconds())`; if `age < 0` set `age = 0`; if `asOf.IsZero()` (before the first build) set `as_of` to `""` and `age = 0`
- answer `200` with `LockListResponse{Items: items, Total: len(items), Vault: index.VaultName(), Head: index.Head(), IndexAgeSeconds: age, AsOf: asOf.UTC().Format(time.RFC3339)}`
- no git-rest call, no per-request disk read, no query parameters.

## 7. Tests

Ginkgo v2 / Gomega; every top-level `Describe` contains the word `Lock` so `-ginkgo.focus 'Lock'` selects it. Do not edit any pre-existing (pre-spec) `*_test.go` file (AC4); `pkg/handler/lock_test.go`, created new by prompt 2 on this branch, may be extended here (7.4).

7.1 `pkg/lock_test.go` (package `vaultapi_test`, `Describe("Lock liveness", ...)`): table test for `LockLive` — empty lock_id → false (even with valid_until set); future valid_until → true; exactly `valid_until + 2m == now` → true; `now` one second past `valid_until + 2m` → false; absent valid_until with lock_id → true; unparseable valid_until with lock_id → true; lock_id empty with valid_until set → false.

7.2 `pkg/lock_projection_test.go` (package `vaultapi_test`, `Describe("Lock projection", ...)`):
- fixture vault with task pages carrying the five lock fields; `Build` with `Config{LockEnabled: true}` → `QueryTasks`/`GetTask` rows carry the five fields; `Build` with `LockEnabled: false` → all five zero/empty and the JSON of a task list row contains no key matching `lock_`.
- `LiveLocks(now)` lists only live rows (valid_until 5 minutes ahead, valid_until 1 minute in the past inside the 2-minute margin, lock_id with absent valid_until, lock_id with unparseable valid_until), omits an ended lock (5 minutes in the past), omits unlocked rows, is sorted by path, and every item's `LockKeys` is non-nil (an item with no keys serialises `[]`).
- A degraded page (unparseable YAML — e.g. a trailing `foo: [` line — whose frontmatter still carries `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until` and a `lock_keys` list) is listed by `LiveLocks(now)` with the scanned values (`lock_keys` read from the indented `- ` lines), not silently omitted; with `LockEnabled: false` the same page's row carries no lock fields and `LiveLocks` is empty.
- `LastConfirmed()` is non-zero after `Build` and advances (`After(before)`, not `!=`) when `Verify()` confirms an unmoved tree.

7.3 `pkg/lock_snapshot_test.go` (package `vaultapi_test`, `Describe("Lock snapshot identity", ...)`): using the snapshot test helpers/pattern from `pkg/index_snapshot_test.go`, a header exported with `LockEnabled: true` is rejected by `ValidateSnapshotHeader` on an index with `LockEnabled: false`, a header with `LockEnabled: false` is rejected by an index with `LockEnabled: true`, and a matching setting is accepted. Also round-trip a snapshot through `NewFileIndexSnapshotStore` (the gob-encoded persistence path `Load`/`Save` uses): build and export a snapshot from an index with `LockEnabled: true`, `Save` it, then `Load` it into a fresh index with `LockEnabled: false` and assert the error satisfies `IsSnapshotRejected` (and wraps `ErrSnapshotRejected`); `Load` it into a fresh index with `LockEnabled: true` and assert it returns the snapshot with no error. This proves the new header field survives gob persistence, not only in-memory validation.

7.4 `pkg/handler/lock_test.go` additions (package `handler_test`, `Describe("Lock list", ...)`):
- AC3 fixture: index built with `LockEnabled: true` over a vault whose tasks are: a task with a live lock (`lock_valid_until` 5 minutes ahead, `lock_keys` carrying `task/...`, `pr/...`, `repo/...`), a task with an ended lock (`lock_valid_until` 5 minutes in the past), a task whose lock is 1 minute past `lock_valid_until` (inside the 2-minute margin, still live), a task with `lock_id` and an unparseable `lock_valid_until` (listed, fail closed), a task with `lock_id` and no `lock_valid_until` (listed, fail closed), and a task with no lock fields. Commit the fixture so `index.Head()` is a real commit; inject a clock set to a whole-second offset after the index build: `clock.SetNow(libtime.DateTime(index.LastConfirmed().Add(offset)))` with `offset` a whole number of seconds (e.g. 90 * time.Second), so the RFC3339 `as_of` and the truncated `index_age_seconds` agree without nanosecond drift. `GET /api/v1/locks` via `NewHandlerWithLocks` enabled answers `200` with exactly the four live entries, each carrying `task_id`, `title`, `path`, `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until`, `lock_keys`; `total == len(items) == 4`; `vault` is the primary vault name; `head` equals `index.Head()`; `index_age_seconds` equals the whole-second age from the injected clock (truncate both sides to seconds); `as_of` is RFC3339 and equals `index.LastConfirmed().UTC().Format(time.RFC3339)` (the instant `index_age_seconds` counts from). The test fails if the expiry filter is removed (ended lock appears) or the margin is changed (the 1-minute-past lock disappears).
- AC4 golden + default config: the deterministic fixture from step 0 (one task carrying `lock_*` fields, pinned mtimes); build the index with `LockEnabled: false`; `GET /api/v1/tasks` via `handler.NewHandler` equals `testdata/lock-off-task-list.json` (normalise `index_age_seconds` to 0 in both before comparing) and no key matching `lock_` appears in any row; with default config `GET /api/v1/locks` and the three task lock routes answer `404` and the fake lock client recorded zero calls.

</requirements>

<constraints>
- With `--lock-enabled=false` (default) the routes answer `404`, the task list carries no `lock_*` fields, and the existing test suites pass with no edits to existing `*_test.go` files.
- A persisted index snapshot is reused only under the same lock-enabled setting (the snapshot header includes it), so a snapshot written with the flag on never serves lock fields with the flag off.
- The list is served from the primary index: no git-rest call and no per-request disk read; `items` is sorted by `path`; `lock_keys` is `[]` when absent (never `null`); `total` equals `len(items)`.
- Liveness on vault-api's injected clock: `lock_id` non-empty AND (`lock_valid_until` absent or unparseable, or `lock_valid_until + 2 minutes >= now`); anything earlier is omitted; pages without lock fields are omitted.
- Memory: the lock fields are five fields on the task row type (empty for unlocked rows); no new retained map and no body retained.
- Only git-rest's lock path writes `lock_*` into a task file; vault-api's ordinary write endpoints are unchanged.
- Errors are wrapped with `github.com/bborbe/errors`; GoDoc on every exported item; Interface → Constructor → Struct → Method.
- Tests use Ginkgo v2 / Gomega; no new runtime dependency; no cluster deploy.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass (including `TestBuildPeakAllocation`); `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
GOFLAGS=-buildvcs=false go test ./pkg -count=1 -ginkgo.focus 'Lock' -ginkgo.v
GOFLAGS=-buildvcs=false go test ./pkg/handler -count=1 -ginkgo.focus 'Lock' -ginkgo.v
GOFLAGS=-buildvcs=false go test ./pkg -run TestBuildPeakAllocation -count=1
make precommit
```

All must exit 0. Then every line must print `ok`:

```
grep -q 'LockEnabled' pkg/index.go && echo ok
grep -q 'scanFrontmatterList' pkg/lock.go && echo ok
grep -q 'func (i \*Index) LiveLocks' pkg/index.go && echo ok
grep -q 'func (i \*Index) LastConfirmed' pkg/index.go && echo ok
grep -q 'LockEnabled' pkg/index_snapshot.go && echo ok
grep -q 'LockEnabled' main.go && echo ok
test -f pkg/handler/testdata/lock-off-task-list.json && echo ok
grep -q 'index_age_seconds' pkg/handler/lock.go && echo ok
grep -q 'as_of' pkg/handler/lock.go && echo ok
```

Before you finish, re-run `<verification>` and confirm it passes; walk AC3 and AC4 against the change.
</verification>
