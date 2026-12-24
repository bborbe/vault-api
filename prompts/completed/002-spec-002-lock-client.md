---
status: completed
spec: [002-task-file-lock]
summary: 'Implemented and verified the git-rest lock client (LockClient: TakeLock, ReadLock, ReleaseLock) with wire types, relayed LockError vs ErrLockUpstream classification, gateway headers, per-call timeouts, write-stall tracker opt-in, Ginkgo tests, and CHANGELOG entry.'
execution_id: 81be29ac-6305-5f00-ad95-836521a8307f-exec-002-spec-002-lock-client
dark-factory-version: dev
created: "2026-12-23T22:45:00Z"
queued: "2026-12-23T21:38:57Z"
started: "2026-12-24T09:12:12Z"
completed: "2026-12-24T09:19:42Z"
---

# Git-rest lock client

<summary>
- The service gains a client for git-rest's three task-file lock endpoints: take, read and release.
- Each lock call sends the gateway initiator header and the gateway secret when one is configured, and URL-escapes every segment of the vault-relative task path.
- Take and release use a dedicated, longer client timeout; the read keeps the short client timeout it is constructed with.
- A connection failure, timeout, cancelled caller, non-JSON answer or answer missing the required fields is reported as an upstream failure, never as an empty or free lock.
- A non-success answer from git-rest keeps its exact status code and raw body so the caller can relay it unchanged.
- A read whose lock id is present with an absent or unparseable expiry is accepted verbatim (the caller treats it as live), while a read with an expiry but no lock id is rejected as malformed.
- Lock calls never feed the write-stall tracker when the client is built without one; a supplied tracker would flip, proving the assertion can fail.
- Existing file-write and claim-ref client behaviour is unchanged.
</summary>

<objective>
Add the git-rest lock client (`LockClient`: `TakeLock`, `ReadLock`, `ReleaseLock`) that speaks git-rest spec 028's frozen HTTP lock contract, classifies relayed error answers separately from upstream failures, and carries the gateway headers and per-call timeouts, so the handlers in the next prompt can relay the contract fail-closed.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/002-task-file-lock.md` — Assumptions, Desired Behavior 1, 6, 8, Constraints, Failure Modes, AC2 (client half), AC6.
- `pkg/gitrest/client.go` — `HeaderGatewaySecret`, `HeaderGatewayInitator`, `Initiator`, `encodePath`, `StatusError`, `Option` / `WithHealth`, `clientOptions`, `NewClient`.
- `pkg/gitrest/refs.go` — `NewRefClient`, `newRequest`, `do`, `ErrClaimConflict`, the raw-status handling and decode style to follow.
- `pkg/gitrest/health.go` — `Health`, `NewHealth`, `NewHealthWithBounds`, `WithHealth`, `Stalled`.
- `pkg/gitrest/refs_test.go` — httptest recording server and Ginkgo v2 / Gomega test style.

The git-rest lock contract is fixed by git-rest spec 028 and is NOT in this repository:

- `POST /api/v1/locks/{path}` with JSON body `{"lock_cluster","lock_job","lock_id","lock_valid_until","lock_keys"}` → `200 {"lock_id","lock_valid_until","head_sha"}`.
- `GET /api/v1/locks/{path}` → `200 {"lock_id","lock_valid_until","head_sha"}`; empty `lock_id` and `lock_valid_until` when the file has no lock fields.
- `DELETE /api/v1/locks/{path}?lock_id=<id>` → `200 {"head_sha"}`.
- Errors: `400`, `404`, `409` (`LOCK_HELD`, `LOCK_CONFLICT`, `LOCK_ID_MISMATCH`), `422` (`MISSING_FRONTMATTER`), `503`. A `LOCK_HELD` body is `{"error":{"code":"LOCK_HELD","message":"..."},"lock_id":"...","lock_valid_until":"...","lock_keys":["..."]}`.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-functional-options-pattern.md`
</context>

<requirements>

## 1. Wire types and errors — new file `pkg/gitrest/locks.go`

1.1 Add the wire types, with the JSON tags git-rest uses verbatim:

```go
// LockRequest is the POST /api/v1/locks/{path} request body.
type LockRequest struct {
    LockCluster    string   `json:"lock_cluster"`
    LockJob        string   `json:"lock_job"`
    LockID         string   `json:"lock_id"`
    LockValidUntil string   `json:"lock_valid_until"`
    LockKeys       []string `json:"lock_keys"`
}

// LockResult is the POST /api/v1/locks/{path} 200 response body.
type LockResult struct {
    LockID         string `json:"lock_id"`
    LockValidUntil string `json:"lock_valid_until"`
    HeadSHA        string `json:"head_sha"`
}

// LockState is the GET /api/v1/locks/{path} 200 response body.
type LockState struct {
    LockID         string `json:"lock_id"`
    LockValidUntil string `json:"lock_valid_until"`
    HeadSHA        string `json:"head_sha"`
}

// LockReleaseResult is the DELETE /api/v1/locks/{path} 200 response body.
type LockReleaseResult struct {
    HeadSHA string `json:"head_sha"`
}
```

1.2 Add the upstream-failure sentinel and the relayed-status error:

```go
// ErrLockUpstream marks a transport failure, a timeout, a cancelled caller, or a
// 2xx answer that does not decode and validate as the lock contract shape. It is
// never wrapped by LockError; handlers map it to 503 LOCK_UPSTREAM_FAILED.
var ErrLockUpstream = stderrors.New("lock upstream failed")

// LockError is a non-2xx answer from git-rest's lock routes. Body is the raw
// response body bytes so the handler can relay a relayed status byte-for-byte.
type LockError struct {
    StatusCode int
    Body       []byte
}

// Error returns the git-rest status and the body it answered with.
func (e *LockError) Error() string
```

`LockError` must NOT wrap `ErrLockUpstream` (an `errors.Is(err, ErrLockUpstream)` on a `LockError` must be false). Transport errors, context cancellation/deadline, decode errors and shape-validation errors MUST wrap `ErrLockUpstream` (`errors.Wrapf(ctx, ErrLockUpstream, ...)` from `github.com/bborbe/errors`).

## 2. Interface and constructor

2.1 Define the interface in `pkg/gitrest/locks.go`:

```go
// LockClient takes, reads and releases the lock inside one task file through
// git-rest's lock endpoints. It is separate from Client and RefClient because a
// lock call has a third outcome — a relayed refusal (409/422) whose body the
// caller must see — that a file write does not report.
type LockClient interface {
    // TakeLock posts the five lock fields to POST /api/v1/locks/{path}.
    TakeLock(ctx context.Context, path string, request LockRequest) (LockResult, error)
    // ReadLock performs git-rest's fresh remote read at GET /api/v1/locks/{path}.
    ReadLock(ctx context.Context, path string) (LockState, error)
    // ReleaseLock deletes the lock at DELETE /api/v1/locks/{path}?lock_id=<id>.
    ReleaseLock(ctx context.Context, path string, lockID string) (LockReleaseResult, error)
}
```

2.2 Add the constructor:

```go
// NewLockClient returns a LockClient that talks to baseURL. ReadLock uses
// httpClient; TakeLock and ReleaseLock use a copy of it with Timeout set to
// lockTimeout. The gateway headers match NewClient: initiator always, secret only
// when non-empty. Options are honoured like NewClient's, but the caller that must
// not feed the write-stall tracker builds it with no WithHealth option.
func NewLockClient(
    baseURL string,
    gatewaySecret string,
    httpClient *http.Client,
    lockTimeout time.Duration,
    options ...Option,
) LockClient
```

- `httpClient == nil` falls back to `http.DefaultClient` for the read; derive the take/release client by copying the value (`derived := *baseClient; derived.Timeout = lockTimeout`) so the Transport is shared.
- Trim a trailing `/` from `baseURL`, as `NewClient` does.
- Honour `options ...Option` through the same `clientOptions` (`WithHealth`) so `WithHealth` works like the sibling clients; when no option is passed, no tracker exists and no call records anything.
- Do not add a new dependency.

## 3. Request construction and response handling

3.1 Every lock request carries `HeaderGatewayInitator: Initiator` unconditionally and `HeaderGatewaySecret` only when `gatewaySecret != ""`.

3.2 Paths and query:

- Take: `POST {baseURL}/api/v1/locks/{encodePath(path)}`, `Content-Type: application/json`, JSON body of the `LockRequest`.
- Read: `GET {baseURL}/api/v1/locks/{encodePath(path)}`.
- Release: `DELETE {baseURL}/api/v1/locks/{encodePath(path)}?lock_id={url.QueryEscape(lockID)}`.
- `encodePath` is the existing helper in `pkg/gitrest/client.go` (each segment escaped, separators kept).

3.3 One HTTP call per method call — no retry, no second request.

3.4 Non-2xx handling (any status, including `400`, `404`, `409`, `422`, `500`, `502`, `503` and any other): read the raw body with `io.LimitReader(response.Body, 64*1024)`, do NOT trim or re-encode it, and return `errors.Wrap(ctx, &LockError{StatusCode: response.StatusCode, Body: body}, "<call> through git-rest")`. This holds for every method so the handler can decide between relaying and normalising.

3.5 2xx handling: decode the body into the method's wire type. Any decode error (non-JSON, array, scalar, `null`) or shape-validation failure returns `errors.Wrapf(ctx, ErrLockUpstream, "<call>: <reason>")` together with the zero-value result. Validate:

- Take: `head_sha` non-empty AND `lock_id` non-empty.
- Read: `head_sha` non-empty; reject the malformed shape `lock_id == "" && lock_valid_until != ""`; accept `lock_id == "" && lock_valid_until == ""` (file has no lock fields); accept a non-empty `lock_id` with an empty or unparseable `lock_valid_until` verbatim (fail-closed live answer — do NOT parse or reject the timestamp here); accept both non-empty verbatim (do NOT evaluate expiry here).
- Release: `head_sha` non-empty.

3.6 Log a WARN line naming the call (`TakeLock`/`ReadLock`/`ReleaseLock`) and the failure on every upstream error (transport, timeout, decode/validation, unexpected status), using `glog.Warningf` (the package already imports `github.com/golang/glog` via `health.go`).

3.7 Write-stall tracker: when built with no options, no call touches any `Health`. When built with `WithHealth(health)`, record each call the way `client.do` does (`finish := health.Start("<call>")`, `defer func() { finish(err) }()`), so a test can prove the tracker would flip if it were attached.

## 4. Tests — new file `pkg/gitrest/locks_test.go`

Package `gitrest_test`, Ginkgo v2 / Gomega. The top-level `Describe` must contain the word `Lock` so `-ginkgo.focus 'Lock'` selects every spec. Use an `httptest.NewServer` that records method, `r.URL.EscapedPath()`, `r.URL.RawQuery`, both gateway headers and the raw body, and answers a configurable status/body.

Cover:

4.1 Headers and wire shape:
- `TakeLock` with secret `"shared-secret"` records `POST`, `/api/v1/locks/25%20Tasks/Name.md`, `X-Gateway-Initator: vault-api`, `X-Gateway-Secret: shared-secret`, `Content-Type: application/json`, and a JSON body carrying the five fields unchanged; returns `LockResult` with `lock_id`, `lock_valid_until`, `head_sha`.
- Empty gateway secret sends no `X-Gateway-Secret` header.
- `ReadLock` records `GET` on the escaped path and decodes `LockState`.
- `ReleaseLock` records `DELETE` on the escaped path with `?lock_id=<escaped id>` and decodes `head_sha`.

4.2 Read answers relayed verbatim:
- `lock_id` non-empty with empty `lock_valid_until` → accepted, fields returned as-is.
- `lock_id` non-empty with an unparseable `lock_valid_until` (e.g. `"not-a-time"`) → accepted, fields returned as-is.
- `lock_id` empty and `lock_valid_until` empty → accepted (free).

4.3 Non-2xx answers are `*LockError` with the exact status and raw body:
- 409 `LOCK_HELD` body with `lock_id`/`lock_valid_until`/`lock_keys` sibling to `error` → `errors.As` finds `*LockError`, `StatusCode == 409`, `Body` byte-identical to the server's body, and `errors.Is(err, ErrLockUpstream)` is false.
- 409 `LOCK_CONFLICT`, 409 `LOCK_ID_MISMATCH`, 422 `MISSING_FRONTMATTER`, 404, 400, 500, 503 → same classification with the exact status and body (a 500 answer is a `*LockError` with status 500 and the raw body — the handler maps it to `503 LOCK_UPSTREAM_FAILED` in the next prompt).

4.4 Upstream failures return `ErrLockUpstream` with a zero-value result (assert the returned struct is zero, not a partial answer):
- closed server (connection refused / dial error).
- a short-timeout HTTP client against a handler that sleeps longer than the timeout.
- a caller context that expires (`context.WithTimeout`) before the server answers — returns an upstream failure, never a 200.
- a 200 with a non-JSON body, a 200 missing `head_sha`, and a 200 with `lock_id` empty and `lock_valid_until` set (the last one on `ReadLock`; also assert take's missing `head_sha`/empty `lock_id` and release's missing `head_sha`). A `null` 200 body fails validation at the `head_sha` check (json.Unmarshal accepts `null` as a zero struct), so assert it returns an upstream failure too.

4.5 Timeouts:
- A take against a test server that answers after 15 s returns `200` (not an upstream failure) when the base `httpClient` has `Timeout: 5 * time.Second` and the lock client is built with `lockTimeout = 60 * time.Second` (the test takes ~15 s; the short base timeout proves the lock client overrides the timeout with `lockTimeout`).
- A read against a test server that never answers returns an upstream failure after ~10 s when the read `httpClient` has `Timeout: 10 * time.Second` (the test takes ~10 s).

4.6 Write-stall tracker:
- With a `Health` built via `gitrest.NewHealthWithBounds(10*time.Millisecond, time.Minute)` and a lock client built WITHOUT `WithHealth`, three takes that each exceed the short threshold (e.g. server sleeps 30 ms) leave the stalled flag from `stalled, _ := health.Stalled()` false.
- A control lock client built WITH `WithHealth(health)` and the same three slow takes flips `stalled, _ := health.Stalled()` to true — this proves the assertion above can fail.

</requirements>

<constraints>
- The git-rest interface is fixed by spec 028: no new git-rest call, field or status; vault-api never calls `/api/v1/files/` or `/api/v1/refs/` for a lock.
- Error codes: vault-api's own are `INVALID_BODY`, `NOT_FOUND` and `LOCK_UPSTREAM_FAILED`; relayed git-rest codes stay verbatim — `LOCK_HELD`, `LOCK_CONFLICT`, `LOCK_ID_MISMATCH`, `MISSING_FRONTMATTER`.
- Take and release use the lock timeout (default 60 s, must be > 0); the check keeps the 10 s client timeout; every call runs on the caller's context.
- The lock client does not feed the shared write-stall tracker when built without `WithHealth`; a take or release lasting up to the lock timeout is expected, not a stall.
- Errors are wrapped with `github.com/bborbe/errors`; logging uses `github.com/golang/glog`; GoDoc on every exported item; Interface → Constructor → Struct → Method.
- New code follows the repo's patterns; tests use Ginkgo v2 / Gomega; no new runtime dependency; no cluster deploy.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass; `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
GOFLAGS=-buildvcs=false go test ./pkg/gitrest -count=1 -ginkgo.focus 'Lock' -ginkgo.v
make precommit
```

All must exit 0. Then every line must print `ok`:

```
grep -q 'type LockClient interface' pkg/gitrest/locks.go && echo ok
grep -q 'ErrLockUpstream' pkg/gitrest/locks.go && echo ok
grep -q 'type LockError struct' pkg/gitrest/locks.go && echo ok
grep -q 'func NewLockClient' pkg/gitrest/locks.go && echo ok
grep -q 'LockRequest' pkg/gitrest/locks.go && echo ok
grep -q 'LockReleaseResult' pkg/gitrest/locks.go && echo ok
```

Before you finish, re-run `<verification>` and confirm it passes; walk AC2 (client half) and AC6 against the change.
</verification>
