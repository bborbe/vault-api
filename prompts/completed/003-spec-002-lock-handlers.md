---
status: completed
spec: [002-task-file-lock]
summary: Added the lock-enabled task-file lock handlers (take/check/release), extended the git-rest lock client with status/phase/lock_job presence checks, wired --lock-enabled and --lock-timeout flags, and added tests, README and CHANGELOG updates.
execution_id: 81be29ac-6305-5f00-ad95-836521a8307f-exec-003-spec-002-lock-handlers
dark-factory-version: dev
created: "2026-12-23T22:45:00Z"
queued: "2026-12-23T21:39:01Z"
started: "2026-12-24T09:19:43Z"
completed: "2026-12-24T09:34:54Z"
---

# Task lock handlers behind the lock-enabled flag

<summary>
- With the lock feature disabled (the default) the service registers no lock routes and every lock path answers 404.
- With it enabled, callers address take, check and release by task id; the service resolves the id to the task's vault path through the index and forwards the call to git-rest.
- The five lock fields are validated strictly; unknown fields, missing values, a non-RFC3339 expiry and empty key entries are refused before any upstream call.
- A resolved path that is not a direct child of the tasks directory is refused as not found and never reaches git-rest.
- Successful answers echo the task id and path with git-rest's lock fields; a free file is reported with empty lock values and no derived boolean.
- git-rest's lock-held, conflict, id-mismatch and missing-frontmatter answers are passed back with their original status and exact body, including the blocking lock's fields.
- git-rest's not-found and bad-request answers become the service's structured errors; any upstream failure or malformed answer becomes an upstream-failed error with no lock data, never a false free or taken answer.
- Take and release use the longer lock timeout, the check keeps the short timeout, and the lock client never counts toward the write-stall signal.
- Two new flags default to off and sixty seconds; a non-positive timeout is a startup error.
</summary>

<objective>
Expose `POST`, `GET` and `DELETE /api/v1/tasks/{id}/lock` behind `--lock-enabled` (default false): resolve the task id to its vault-relative path, validate the request, call the git-rest lock client from prompt 1 exactly once, and relay git-rest's contract while mapping every failure fail-closed.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/002-task-file-lock.md` — Desired Behavior 1–6 and 8, Constraints, Failure Modes, Security / Abuse, AC1, AC2 (handler half), AC4 (routes), AC5, AC6.
- `prompts/002-spec-002-lock-client.md` and `pkg/gitrest/locks.go` — `LockClient` (`TakeLock`, `ReadLock`, `ReleaseLock`), `LockRequest`, `LockResult`, `LockState`, `LockReleaseResult`, `LockError{StatusCode, Body}`, `ErrLockUpstream`, `NewLockClient`.
- `pkg/handler/claims.go` — handler style, `claimBodyLimit` (64 KiB), `DisallowUnknownFields`, mux `{id}` resolution through `index.GetTask`, structured error mapping, `writeJSON`.
- `pkg/handler/handler.go` — `NewHandler`, `writeDeps`, `registerAPIRoutes`, `registerClaimRoutes`, `gatewaySecretMiddleware`, `writeJSON`.
- `pkg/handler/write.go` — `writeDeps` (carries `index`, `tasksDir`, `clock`).
- `pkg/handler/claims_test.go` — the plain fake-client precedent: handler tests use a hand-written fake struct, NOT a Counterfeiter mock (a deliberate exception to `docs/dod.md`'s Counterfeiter line; no new generated mock is added).
- `pkg/handler/write_test.go` and `pkg/handler/task_projection_test.go` — fixture vault + router construction pattern.
- `pkg/index.go` — `GetTask(id) (TaskItem, bool, string)`.
- `main.go` — `application` flags, `gitRestHTTPClient`, `gitRestOptions`, `refClient`, `boot`'s `handler.NewHandler` call, `libtime.Duration` flags (`RefreshInterval`, `StaleAfter`).
- `pkg/gitrest/client.go` — `encodePath`.

The git-rest lock contract (fixed by git-rest spec 028):

- `POST /api/v1/locks/{path}` body `{"lock_cluster","lock_job","lock_id","lock_valid_until","lock_keys"}` → `200 {"lock_id","lock_valid_until","status","phase","head_sha"}`; `409` (`LOCK_HELD` with `lock_id`/`lock_valid_until`/`lock_keys` sibling to `error`, or `LOCK_CONFLICT`), `422 MISSING_FRONTMATTER`, `404`, `400`, `503`.
- `GET /api/v1/locks/{path}` → `200 {"lock_id","lock_valid_until","lock_job","status","phase","head_sha"}`; `404`, `400`, `503`.
- `status` and `phase` are the task file's frontmatter at the fetched remote head (`lock_job` on the read is the lock's job from the same head). git-rest is the source: a JSON key absent from git-rest's answer is an unexpected shape (the client must reject it as `ErrLockUpstream` → `503`); a key present with an empty string value is valid and relayed empty (the page itself lacks the field).
- `DELETE /api/v1/locks/{path}?lock_id=<id>` → `200 {"head_sha"}`; `409` (`LOCK_ID_MISMATCH` or `LOCK_CONFLICT`), `404`, `400`, `503`.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-json-error-handler-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-http-handler-refactoring-guide.md`
</context>

<requirements>

## 1. Handler dependencies and constructor (`pkg/handler/lock.go`, `pkg/handler/handler.go`)

1.1 Add `LockDeps` in `pkg/handler/lock.go`:

```go
// LockDeps carries the task-file lock surface's dependencies: the git-rest lock
// client and the flag that decides whether the routes are registered at all.
type LockDeps struct {
    Client  gitrest.LockClient
    Enabled bool
}
```

1.2 Keep `NewHandler(...)`'s existing signature byte-for-byte unchanged — existing tests and call sites must compile with no edit (AC4). Have it delegate to an unexported `newHandler(...)` with `LockDeps{}` (disabled).

1.3 Add an exported constructor with the same parameters plus the lock deps, placed immediately before the trailing variadic:

```go
// NewHandlerWithLocks builds the service router like NewHandler, additionally
// registering the task-file lock routes when lock.Enabled is true and a lock
// client is supplied. With lock.Enabled false (or a nil client) no lock route is
// registered and every lock path answers 404.
func NewHandlerWithLocks(
    ctx context.Context,
    index *vaultapi.Index,
    store storage.PageStorage,
    gatewaySecret string,
    vaultPath string,
    tasksDir string,
    vaultName string,
    writer gitrest.Client,
    clock libtime.CurrentDateTime,
    taskPublisher publisher.TaskPublisher,
    refs gitrest.RefClient,
    links *vaultapi.LinkRegistry,
    lock LockDeps,
    changes ...*stream.Hub,
) http.Handler
```

`newHandler` stores `lock` in `writeDeps` (add `lock LockDeps` to `writeDeps` in `pkg/handler/write.go`) and passes it to `registerAPIRoutes`.

1.4 In `registerAPIRoutes`, call `registerLockRoutes(api, deps)` only when `deps.lock.Enabled && deps.lock.Client != nil`. When disabled, register nothing — mux answers `404` for the paths.

1.5 `registerLockRoutes(api *mux.Router, deps writeDeps)` registers only the three task routes in this prompt (the list route `GET /api/v1/locks` is added by the next prompt):

```go
api.Path("/tasks/{id}/lock").Methods(http.MethodPost).HandlerFunc(handleTakeLock(deps))
api.Path("/tasks/{id}/lock").Methods(http.MethodGet).HandlerFunc(handleCheckLock(deps))
api.Path("/tasks/{id}/lock").Methods(http.MethodDelete).HandlerFunc(handleReleaseLock(deps))
```

They sit under the existing `/api/v1` subrouter, so the gateway-secret middleware applies unchanged.

## 2. Path resolution and structured errors (`pkg/handler/lock.go`)

2.1 Error codes as constants:

```go
const (
    ErrorCodeInvalidBody        = "INVALID_BODY"
    ErrorCodeNotFound           = "NOT_FOUND"
    ErrorCodeLockUpstreamFailed = "LOCK_UPSTREAM_FAILED"
)
```

2.2 Structured error writer `writeLockError(w http.ResponseWriter, status int, code string, message string)`: writes `Content-Type: application/json`, the status, and the JSON object `{"error":{"code":"<code>","message":"<message>"}}` via `writeJSON`. This object shape applies to every error body vault-api produces on a lock route (it differs from the older `{"error":"code"}` routes; do not reuse that shape here).

2.3 `resolveLockTask(index *vaultapi.Index, tasksDir string, id string) (vaultapi.TaskItem, bool)`:
- `item, found, _ := index.GetTask(id)`; return false when not found (including an invalid-frontmatter page).
- `item.Path` must be a direct child of `tasksDir`: compare on slash paths — `path.Dir(item.Path) == strings.TrimSuffix(tasksDir, "/")` and `path.Base(item.Path)` non-empty and not `"."`/`".."`. A row under a subfolder (e.g. `25 Tasks/Archive/Sub.md`) returns false.
- On false, the handler answers `404` with `{"error":{"code":"NOT_FOUND","message":"..."}}` and makes no git-rest call.

## 3. Handlers (`pkg/handler/lock.go`)

3.1 Take — `POST /api/v1/tasks/{id}/lock`:
- Resolve the path first (404 `NOT_FOUND` on failure, no git-rest call).
- Decode the JSON body with `json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))` and `decoder.DisallowUnknownFields()` into a struct with the five fields `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until`, `lock_keys`.
- Validate: `lock_cluster`, `lock_job`, `lock_id` non-empty strings; `lock_valid_until` non-empty and parses with `time.Parse(time.RFC3339, ...)`; `lock_keys` non-empty and every entry non-empty. Any decode error (including unknown fields) or validation failure answers `400` `INVALID_BODY` and makes no git-rest call.
- Call `deps.lock.Client.TakeLock(r.Context(), item.Path, gitrest.LockRequest{LockCluster: ..., LockJob: ..., LockID: ..., LockValidUntil: ..., LockKeys: ...})` with the five values verbatim.
- On success answer `200` with `{"task_id": item.ID, "path": item.Path, "lock_id": result.LockID, "lock_valid_until": result.LockValidUntil, "status": result.Status, "phase": result.Phase, "head_sha": result.HeadSHA}` (git-rest's idempotent `200` for the same `lock_id` flows through the same path).

3.2 Check — `GET /api/v1/tasks/{id}/lock`:
- Resolve the path first (404 `NOT_FOUND`, no git-rest call).
- Call `deps.lock.Client.ReadLock(r.Context(), item.Path)`.
- On success answer `200` with `{"task_id": item.ID, "path": item.Path, "lock_id": state.LockID, "lock_valid_until": state.LockValidUntil, "lock_job": state.LockJob, "status": state.Status, "phase": state.Phase, "head_sha": state.HeadSHA}` verbatim — empty strings stay empty strings, an unparseable `lock_valid_until` is relayed as-is, no boolean is derived.

3.2a Extend the git-rest client from prompt 1 (`pkg/gitrest/locks.go`) for the new reply fields — additive, but update the existing `200` answer fixtures in `pkg/gitrest/locks_test.go` to carry `status`/`phase` (and `lock_job` on read): the new presence check rejects answers without them, so prompt 1's existing tests fail until their fixtures include the keys:
- Add `Status string` and `Phase string` to `LockResult`; add `LockJob string`, `Status string`, `Phase string` to `LockState`.
- Decode the git-rest `200` through a wire struct whose `status`, `phase` and `lock_job` fields are `*string`, so presence is distinguishable: a key absent from git-rest's JSON is `ErrLockUpstream` (wrapped, `<call>: missing <key>`), a key present with `""` yields the empty string. Take requires `status` and `phase`; Read requires `status`, `phase` and `lock_job`. Validate `lock_id`/`lock_valid_until` as prompt 1 does (unchanged). Never default a missing key to an empty string.
- Add the matching client cases to `pkg/gitrest/locks_test.go` (extend the file prompt 1 created): a take `200` and a read `200` carrying `status`/`phase`/`lock_job` decode into the fields; a take or read `200` missing `status` or `phase`, and a read `200` missing `lock_job`, return `ErrLockUpstream`; a `200` with `"status":""`, `"phase":""` and `"lock_job":""` present decodes to empty strings with no error.

3.3 Release — `DELETE /api/v1/tasks/{id}/lock?lock_id=<id>`:
- Resolve the path first (404 `NOT_FOUND`, no git-rest call).
- Read `lockID := r.URL.Query().Get("lock_id")`; empty answers `400` `INVALID_BODY` with no git-rest call.
- Call `deps.lock.Client.ReleaseLock(r.Context(), item.Path, lockID)`.
- On success answer `200` with `{"task_id": item.ID, "path": item.Path, "head_sha": result.HeadSHA}`.

3.4 Error mapping `writeLockUpstreamError(ctx, w, err, call)` (one call per request, no retry; log WARN naming the call and the upstream failure with `glog.Warningf`):
- `var lockErr *gitrest.LockError; errors.As(err, &lockErr)`:
  - `409` or `422` → relay the status and `lockErr.Body` byte-for-byte: set `Content-Type: application/json`, write `lockErr.StatusCode`, then `w.Write(lockErr.Body)` unchanged (do not trim, re-encode or add a newline). This covers `409 LOCK_HELD` (with `lock_id`, `lock_valid_until`, `lock_keys` sibling to `error`), `409 LOCK_CONFLICT`, `409 LOCK_ID_MISMATCH` (including when the task file carries no lock fields — vault-api does NOT short-circuit), and `422 MISSING_FRONTMATTER`.
  - `404` → `404` structured `NOT_FOUND`.
  - `400` → `400` structured `INVALID_BODY`.
  - any other status (`500`, `502`, `503`, any unexpected code) → `503` structured `LOCK_UPSTREAM_FAILED`.
- any other error (wraps `gitrest.ErrLockUpstream`, transport/timeout/decode/shape validation) → `503` structured `LOCK_UPSTREAM_FAILED`.
- Every `LOCK_UPSTREAM_FAILED` body carries only `{"error":{"code":"LOCK_UPSTREAM_FAILED","message":"..."}}` — never `lock_id`, `lock_valid_until`, `lock_job`, `status`, `phase`, `head_sha` or any lock data.

## 4. Flags and wiring (`main.go`)

4.1 Add two flags to the `application` struct, following the existing `arg:` / `env:` / `usage:` / `default:` tag style:

```go
LockEnabled bool             `required:"false" arg:"lock-enabled" env:"LOCK_ENABLED" usage:"serve the task-file lock routes (POST/GET/DELETE /api/v1/tasks/{id}/lock) and project lock fields on task rows; off by default" default:"false"`
LockTimeout libtime.Duration `required:"false" arg:"lock-timeout" env:"LOCK_TIMEOUT" usage:"HTTP client timeout for lock take and release (git-rest may run up to 5 fetch-and-push attempts); must be longer than 0" default:"60s"`
```

4.2 Add `func (a *application) validateLockConfig(ctx context.Context) error` returning `errors.Wrapf(ctx, errors.Errorf("lock timeout must be > 0, got %s", a.LockTimeout.Duration()), "validate lock config")` when `a.LockTimeout.Duration() <= 0`, nil otherwise; call it as `a.validateLockConfig(ctx)` at the very top of `boot(ctx, gate)` before building the index or opening anything, so a non-positive timeout is a startup error.

4.3 Add `func (a *application) lockClient() gitrest.LockClient` returning `gitrest.NewLockClient(a.GitRestURL, a.gitRestSecret(), gitRestHTTPClient(), a.LockTimeout.Duration())` — deliberately WITHOUT `a.gitRestOptions()`: the lock client must not be attached to the write-stall tracker, so a take or release lasting up to the lock timeout never counts as a stalled round-trip and `/readiness`'s `write_stall` is unchanged by lock traffic. Add a comment saying so. This omission is guarded mechanically (5.6 and the verification grep), not only by the comment.

4.4 In `boot`, construct `lockClient := a.lockClient()` and replace the `handler.NewHandler(...)` call with `handler.NewHandlerWithLocks(..., handler.LockDeps{Client: lockClient, Enabled: a.LockEnabled}, changes)` passing the same existing arguments.

## 5. Tests

Ginkgo v2 / Gomega. New file `pkg/handler/lock_test.go` (package `handler_test`), top-level `Describe("Lock handlers", ...)` so `-ginkgo.focus 'Lock'` selects every spec. Use a plain `fakeLockClient` (a hand-written struct recording the last call and returning configurable results/errors, like `fakeRefClient` in `claims_test.go`) — no Counterfeiter mock. New file `main_lock_internal_test.go` (package `main`) for the timeout validation.

5.1 AC1 — relay contract with a test git-rest server: an `httptest.NewServer` implementing spec 028's three endpoints (recording method, `EscapedPath()`, `RawQuery`, decoded body; answering per test case) + a real `gitrest.NewLockClient(server.URL, secret, &http.Client{Timeout: 10*time.Second}, time.Minute)` + a fixture vault with one task file with frontmatter (`25 Tasks/Alpha.md`, identifier `task-1`) + `NewHandlerWithLocks` enabled:
- `POST /api/v1/tasks/task-1/lock` with `{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"<uuid>","lock_valid_until":"<RFC3339 later than now>","lock_keys":["task/task-1","pr/Seibert-Data/agent/60","repo/Seibert-Data/agent"]}` → `200` with `task_id`, `path`, `lock_id`, `lock_valid_until`, `status`, `phase`, `head_sha`; the test server recorded `POST /api/v1/locks/25%20Tasks/Alpha.md` whose JSON body carries the five fields unchanged.
- `GET /api/v1/tasks/task-1/lock` → `200` with the same `lock_id`, `lock_valid_until`, `lock_job`, `status`, `phase` and `head_sha`; the test server recorded `GET` on the escaped path.
- a check whose server answer has `lock_id` with empty `lock_valid_until` → `200` verbatim; a check whose answer has `lock_id` with an unparseable `lock_valid_until` → `200` verbatim.
- a server answer with `"status":""`, `"phase":""` (and `"lock_job":""` on the check) present → `200` with empty strings (a page without `status`/`phase`, and no lock for `lock_job`).
- a server answer missing `status` or `phase` (take or check) or missing `lock_job` (check) — an older git-rest — → `503 LOCK_UPSTREAM_FAILED` with no lock data; vault-api never invents an empty value.
- `DELETE /api/v1/tasks/task-1/lock?lock_id=<id>` → `200` with `task_id`, `path`, `head_sha`; the server recorded `DELETE /api/v1/locks/25%20Tasks/Alpha.md?lock_id=<id>`.
- a second `POST` with a different `lock_id` while held → `409` with git-rest's body relayed byte-for-byte (`error.code` `LOCK_HELD` with top-level `lock_id`, `lock_valid_until`, `lock_keys`).
- a repeat `POST` with the same `lock_id` → `200` with `head_sha` equal to the fetched head and the server recorded no new commit.
- an exhausted take → `409` with `error.code` `LOCK_CONFLICT` relayed byte-for-byte.

5.2 AC2 — failed read / lost reply with the fake lock client (each case returns `503` with `{"error":{"code":"LOCK_UPSTREAM_FAILED","message":"..."}}` and no `lock_id`, `lock_valid_until` or `head_sha` in the body):
- unreachable git-rest (fake returns a wrapped `gitrest.ErrLockUpstream` carrying a dial/connection error).
- timeout (fake returns a wrapped `context.DeadlineExceeded` / `gitrest.ErrLockUpstream`).
- unknown answer (fake returns a wrapped `gitrest.ErrLockUpstream`; plus a handler test with the real `gitrest.NewLockClient` against a test server answering a `200` that is not JSON, a `200` missing `head_sha`, a `200` missing `status`/`phase`/`lock_job`, a `200` with `lock_id` empty and `lock_valid_until` set, and a `500`, each → `503 LOCK_UPSTREAM_FAILED`).
- the same three categories on take and release → `503 LOCK_UPSTREAM_FAILED` and no `head_sha`.

5.3 AC5 — validation and status relay:
- `POST` with each of: missing/empty `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until` or `lock_keys`; non-RFC3339 `lock_valid_until`; an empty string in `lock_keys`; an unknown JSON field → `400` `INVALID_BODY` and zero git-rest calls recorded.
- `DELETE` without `lock_id` → `400` `INVALID_BODY` and zero calls.
- unknown task id → `404` `NOT_FOUND` and zero calls.
- a task row whose path is not a direct child of the tasks directory → `404` `NOT_FOUND` and zero calls: seed it via `index.UpsertTask(ctx, domain.NewPage(map[string]any{"task_identifier": "sub-1", "status": "in_progress"}, domain.FileMetadata{Name: "Sub", FilePath: filepath.Join(vaultPath, "25 Tasks", "Archive", "Sub.md")}, domain.Content("---\ntask_identifier: sub-1\nstatus: in_progress\n---\nbody\n")))` (precedent: `pkg/handler/task_create_index_test.go`), then call the route by `sub-1`.
- relayed byte-for-byte: `409 LOCK_HELD` (with sibling fields), `409 LOCK_CONFLICT`, `409 LOCK_ID_MISMATCH` on release — both when the `lock_id` differs and when the task file carries no lock fields (assert the fake client was still called and git-rest's body was relayed), `422 MISSING_FRONTMATTER`.
- normalised: git-rest `404` → `404` `{"error":{"code":"NOT_FOUND",...}}`; git-rest `400` → `400` `{"error":{"code":"INVALID_BODY",...}}`; git-rest `500` and `503` → `503` `LOCK_UPSTREAM_FAILED`.

5.4 AC4 (routes) — default config: build the router with `handler.NewHandler(...)` (or `NewHandlerWithLocks` with `LockDeps{}` / `Enabled: false`); `POST`, `GET` and `DELETE` on `/api/v1/tasks/task-1/lock` answer `404` and the fake client recorded zero calls.

5.5 AC6 (handler) — gateway gate: build the router with `NewHandlerWithLocks` enabled, a gateway secret, and the fake client; a lock call without `X-Gateway-Secret` answers `401` (the same status as any other `/api/v1/*` call without the header) and the fake client recorded zero calls; the same call with the header succeeds.

5.6 `main_lock_internal_test.go`: `validateLockConfig(ctx)` returns an error for `LockTimeout` 0 and for a negative duration, nil for `60s`. Also a mechanical guard `TestLockClientNotInWriteStallTracker`: read `main.go`, extract the body of `func (a *application) lockClient`, and fail if it mentions `gitRestOptions` (the lock client must never be attached to the write-stall tracker).

</requirements>

<constraints>
- With `--lock-enabled=false` (default) no lock route is registered (`POST`, `GET`, `DELETE` on `/api/v1/tasks/{id}/lock` answer `404`) and no git-rest lock call is made.
- `{id}` resolves through the primary index as `GET /api/v1/tasks/{id}` does (task identifier or filename slug); an unknown id or a row outside the tasks directory's top level answers `404 NOT_FOUND` with no git-rest call.
- The five lock fields are forwarded verbatim; an invalid body answers `400 INVALID_BODY` with no git-rest call; `DELETE` without `lock_id` answers `400 INVALID_BODY` with no git-rest call.
- Reply shapes: take `200` carries `task_id`, `path`, `lock_id`, `lock_valid_until`, `status`, `phase`, `head_sha`; check `200` carries `task_id`, `path`, `lock_id`, `lock_valid_until`, `lock_job`, `status`, `phase`, `head_sha`; release `200` carries `task_id`, `path`, `head_sha`. `status`, `phase` and `lock_job` are relayed from git-rest's answer (git-rest is the source); a git-rest `200` missing one of those keys is an unexpected shape → `503 LOCK_UPSTREAM_FAILED`, never an invented empty value; an empty string value is relayed empty (for `status`/`phase` the page lacks the field; for `lock_job` the file has no lock).
- Error codes: vault-api's own are `INVALID_BODY`, `NOT_FOUND` and `LOCK_UPSTREAM_FAILED`; relayed git-rest codes stay verbatim — `LOCK_HELD`, `LOCK_CONFLICT`, `LOCK_ID_MISMATCH`, `MISSING_FRONTMATTER`. A git-rest `404` becomes `404 NOT_FOUND`, a git-rest `400` becomes `400 INVALID_BODY`, a git-rest `503` (and any other non-relayed status) becomes `503 LOCK_UPSTREAM_FAILED`.
- Every error body vault-api produces on a lock route has the shape `{"error":{"code":"...","message":"..."}}`; relayed git-rest bodies keep their fields verbatim byte-for-byte.
- `--lock-timeout` (default 60 s, must be > 0; `<= 0` is a startup error) applies to take and release; the check keeps the existing 10 s timeout; the inbound request context still bounds every call. The lock client does not feed the shared write-stall tracker.
- The git-rest interface is fixed by spec 028: no new git-rest call, field or status; vault-api retries nothing and makes exactly one git-rest call per request.
- Only git-rest's lock path writes `lock_*` into a task file; vault-api's ordinary write endpoints are unchanged.
- Handler tests use a plain fake lock client as `pkg/handler/claims_test.go` does — no new generated mock.
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `github.com/golang/glog`; GoDoc on every exported item; Interface → Constructor → Struct → Method.
- No new runtime dependency; no cluster deploy.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass; `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
GOFLAGS=-buildvcs=false go test ./pkg/gitrest -count=1 -ginkgo.focus 'Lock'
GOFLAGS=-buildvcs=false go test ./pkg/handler -count=1 -ginkgo.focus 'Lock' -ginkgo.v
GOFLAGS=-buildvcs=false go test . -count=1 -ginkgo.focus 'Lock'
make precommit
```

All must exit 0. Then every line must print `ok`:

```
grep -q 'lock-enabled' main.go && echo ok
grep -q 'lock-timeout' main.go && echo ok
grep -q 'NewHandlerWithLocks' pkg/handler/handler.go && echo ok
grep -q 'NewHandlerWithLocks' main.go && echo ok
grep -q 'LOCK_UPSTREAM_FAILED' pkg/handler/lock.go && echo ok
grep -q 'INVALID_BODY' pkg/handler/lock.go && echo ok
grep -q 'NOT_FOUND' pkg/handler/lock.go && echo ok
grep -q 'validateLockConfig' main.go && echo ok
grep -q 'func (a \*application) lockClient' main.go && echo ok
! grep -A8 'func (a \*application) lockClient' main.go | grep -q 'gitRestOptions' && echo ok
grep -q 'LockJob' pkg/gitrest/locks.go && echo ok
grep -q 'LockJob' pkg/handler/lock.go && echo ok
grep -q '"phase"' pkg/handler/lock.go && echo ok
```

Before you finish, re-run `<verification>` and confirm it passes; walk AC1, AC2 (handler half), AC4 (routes), AC5 and AC6 (handler gate) against the change.
</verification>
