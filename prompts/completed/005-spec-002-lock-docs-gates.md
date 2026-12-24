---
status: completed
spec: [002-task-file-lock]
summary: Documented the four lock routes, flags, reply shapes and error codes in README, added the Unreleased CHANGELOG bullet, and added the opt-in 40,000-task memory measurement test; make precommit exited 0, with flag-on peak 187,562,696 bytes vs flag-off 183,647,400 bytes (ratio 1.021), retained delta 4,241,744 bytes (106.04 bytes/row).
execution_id: 81be29ac-6305-5f00-ad95-836521a8307f-exec-005-spec-002-lock-docs-gates
dark-factory-version: dev
created: "2026-12-23T22:45:00Z"
queued: "2026-12-23T21:39:12Z"
started: "2026-12-24T09:46:20Z"
completed: "2026-12-24T09:52:33Z"
---

# Lock documentation, gates and memory measurement

<summary>
- The README documents the four lock routes, both new flags, the lock list response shape and every lock error code, and links git-rest's lock contract instead of duplicating its status table.
- The changelog carries an entry under Unreleased naming the task-file lock calls.
- A measurement test builds a 40,000-task vault with the lock feature on and off, reports both build peaks and the retained heap delta per row, and asserts the delta stays within 150 bytes per row and the peak within 10% of the off build.
- The existing peak-allocation bar still passes with the feature off.
- The full repository gate passes and no existing test file is edited.
</summary>

<objective>
Finish the task-file lock surface's documentation, changelog entry and bounded-memory evidence so `make precommit` passes and the memory requirement (40,000-task rebuild peak within 10% of the flag-off build, retained lock-field delta at most 150 bytes per row) is measured rather than asserted.
</objective>

<context>
Read `docs/dod.md` for the project Definition of Done. There is no repo-root `CLAUDE.md` — conventions are restated in `<constraints>`.

Read before changing anything:

- `specs/in-progress/002-task-file-lock.md` — AC8, Constraints (README/CHANGELOG, memory), Failure Modes (lock fields projected on 40,000 rows), Verification (container-executable and operator-executable rungs).
- `prompts/002-spec-002-lock-client.md`, `prompts/003-spec-002-lock-handlers.md`, `prompts/004-spec-002-lock-list.md` — the implemented surface this prompt documents.
- `README.md` — the `## Endpoints` table, `## Writes` table, `## Run` flags section, the `### Persisted index` subsection under `## Run`, and style (terse prose, backticked flags).
- `CHANGELOG.md` — the top `## v0.94.5` section; the new `## Unreleased` heading goes above the newest version section.
- `pkg/build_peak_allocation_test.go` — `buildPeakBaselineBytes`, `startPeakHeapSampler`, `readHeapObjects`, `gitCommitFixture`, `writePeakFixture`, the `TestBuildPeakAllocation` bar (`buildPeakBaselineBytes * 60 / 100`).
- `pkg/index.go` — `Config.LockEnabled`, `NewIndex`, `Build`, `QueryTasks`.
- `pkg/handler/testdata/` — checked-in testdata files.

AC7's throwaway-repository probe against the real git-rest and vault-api binaries is operator-executable and lives in the spec's `# Verification` § "Operator-executable"; it is not run inside the container and this prompt adds no script for it.

Coding guides (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/documentation-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
</context>

<requirements>

## 1. README — `README.md`

1.1 Add the four routes to the `## Endpoints` table (or an adjacent short section linked from it), keeping the existing table style:

- `POST /api/v1/tasks/{id}/lock` — take the lock inside the task file; body `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until`, `lock_keys`; 200 answers `task_id`, `path`, `lock_id`, `lock_valid_until`, `status`, `phase`, `head_sha`; off by default (`--lock-enabled`), 404 when off.
- `GET /api/v1/tasks/{id}/lock` — read the lock fresh from the remote (git-rest's real fetch); 200 answers `task_id`, `path`, `lock_id`, `lock_valid_until`, `lock_job`, `status`, `phase`, `head_sha`; empty `lock_id`/`lock_valid_until`/`lock_job` when unlocked, empty `status`/`phase` when the page lacks them; no derived boolean.
- `DELETE /api/v1/tasks/{id}/lock?lock_id=<id>` — release the holder's lock.
- `GET /api/v1/locks` — list every live lock with its keys, served from the primary index.

1.2 Document, in a concise section (for example `## Task file lock`, linked from Endpoints):

- Flags: `--lock-enabled` / `LOCK_ENABLED` (default `false`; when off the four routes answer `404`, no lock fields are projected and no git-rest lock call is made) and `--lock-timeout` / `LOCK_TIMEOUT` (default `60s`, must be `> 0`; HTTP client timeout for take and release; the check keeps the 10 s timeout; the lock client does not feed the write-stall tracker).
- The list response shape: `items` (each with `task_id`, `title`, `path`, `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until`, `lock_keys`), `total`, `vault`, `head`, `index_age_seconds`, `as_of`. Explain that a lock is live while `lock_valid_until + 2 minutes >= now` on vault-api's clock and that an absent or unparseable `lock_valid_until` counts as live (fail closed), `items` is sorted by `path`, and `lock_keys` is `[]` when absent.
- The take/check reply shapes and where `status` and `phase` (and `lock_job` on the check) come from: relayed from git-rest's answer read at the fetched remote head (git-rest is the source); empty only when the task page itself lacks the field (for `lock_job`, when the file has no lock); a git-rest answer missing one of those keys answers `503 LOCK_UPSTREAM_FAILED`.
- The error codes: `LOCK_HELD`, `LOCK_CONFLICT`, `LOCK_ID_MISMATCH`, `MISSING_FRONTMATTER` (relayed from git-rest byte-for-byte), and `LOCK_UPSTREAM_FAILED`, `INVALID_BODY`, `NOT_FOUND` (produced by vault-api). State that every lock error body is `{"error":{"code":"...","message":"..."}}` and that a failed read or upstream failure is never reported as free or taken.
- Link git-rest's lock endpoint contract rather than duplicating its status table: `https://github.com/bborbe/git-rest/blob/master/docs/locks.md`.

1.3 Keep the edit additive; do not reorder or rewrite unrelated README content.

## 2. CHANGELOG — `CHANGELOG.md`

2.1 Add a `## Unreleased` heading at the top of the file, above `## v0.94.5` (create the heading if absent).

2.2 Under it add a `- feat:` bullet naming the task-file lock calls (`POST`/`GET`/`DELETE /api/v1/tasks/{id}/lock`, `GET /api/v1/locks`), the five lock fields, `--lock-enabled` (default false) and `--lock-timeout` (default 60 s), fail-closed relay (`LOCK_HELD`, `LOCK_CONFLICT`, `LOCK_ID_MISMATCH`, `MISSING_FRONTMATTER`, `LOCK_UPSTREAM_FAILED`, `INVALID_BODY`, `NOT_FOUND`), and the index lock projection / snapshot identity. End the bullet with a `Change set:` list naming the files (`pkg/lock.go`, `pkg/model.go`, `pkg/index.go`, `pkg/index_snapshot.go`, `pkg/gitrest/locks.go`, `pkg/handler/lock.go`, `pkg/handler/handler.go`, `main.go`, `README.md`, `CHANGELOG.md`) and the new test files, matching the style of the existing entries.

## 3. Memory measurement test — new file `pkg/lock_memory_test.go`

3.1 Package `vaultapi_test`, plain `testing` — a deliberate exception to `docs/dod.md`'s Ginkgo v2 rule, matching `pkg/build_peak_allocation_test.go` (which this test reuses helpers from). Add `TestLockMemory` that returns immediately with `t.Skip` unless the environment variable `LOCK_MEMORY_MEASURE=1` is set, so `go test ./pkg/...` in `make precommit` stays fast while the measurement is explicitly runnable.

3.2 Fixture: generate a vault of 40,000 task pages committed to git, reusing the fixture pattern of `pkg/build_peak_allocation_test.go` (`gitCommitFixture`, a `storage.PageStorage`, `vaultapi.NewIndex`). Use a compact body so the fixture is practical; each page carries the five lock fields with short values, for example:

```yaml
lock_cluster: nuke
lock_job: j1
lock_id: id000001
lock_valid_until: 2026-12-23T23:59:59Z
lock_keys:
    - task/x
```

3.3 Measure a full `Build` peak live heap (`/memory/classes/heap/objects:bytes`, sampler pattern from `build_peak_allocation_test.go`) once with `LockEnabled: false` and once with `LockEnabled: true` on fresh indexes over the same fixture. Log both peaks and the ratio. Fail when `peakOn > peakOff*110/100` (flag-on peak within 10% of flag-off).

3.4 Measure the retained heap after `runtime.GC()` for an index built with `LockEnabled: false` and one built with `LockEnabled: true` (let the previous index become unreachable and GC before reading the next; use `readHeapObjects`). Log the delta and `delta / 40000` bytes per row. Fail when the bytes per row exceed 150.

3.5 The test prints the flag-on peak, the flag-off peak, the retained delta and the bytes-per-row so the PR body can quote them. Do NOT edit `pkg/build_peak_allocation_test.go`; `TestBuildPeakAllocation` must still pass unchanged.

## 4. Full gate

4.1 Run `make precommit` and fix any formatting, lint (including `funlen`), generated-file or test issue until it exits 0. No existing `*_test.go` file may be edited — only new lock test files and the new `pkg/lock_memory_test.go`.

</requirements>

<constraints>
- The README names the four routes, `--lock-enabled` and `--lock-timeout`, the take/check reply shapes (`status`, `phase`; `lock_job` on the check — relayed from git-rest, missing key → `503`), the lock list response shape (`items`, `total`, `vault`, `head`, `index_age_seconds`, `as_of`) and the error codes (`LOCK_HELD`, `LOCK_CONFLICT`, `LOCK_ID_MISMATCH`, `MISSING_FRONTMATTER`, `LOCK_UPSTREAM_FAILED`, `INVALID_BODY`, `NOT_FOUND`), and links git-rest's `docs/locks.md` rather than duplicating the endpoint contract.
- `CHANGELOG.md` gains a bullet under `## Unreleased` (create the heading if absent), above the newest version section.
- Memory: the lock fields are five fields on the task row type (empty for unlocked rows); no new retained map and no body retained. The 40,000-task rebuild peak with `--lock-enabled=true` is within 10% of the flag-off build, the retained heap delta of the five fields is at most 150 bytes per task row (measured, never a constant), and the existing `TestBuildPeakAllocation` bar (`buildPeakBaselineBytes * 60 / 100`) still passes.
- With `--lock-enabled=false` (default) the routes answer `404`, the task list carries no `lock_*` fields, and existing tests pass with no existing test file edited.
- Only git-rest's lock path writes `lock_*` into a task file; vault-api's ordinary write endpoints are unchanged.
- No new runtime dependency; no cluster deploy.
- Do NOT commit — dark-factory handles git.
- `make precommit` exits 0.
</constraints>

<verification>
Run from the repository root inside the container:

```
make precommit
GOFLAGS=-buildvcs=false go test ./pkg -run TestBuildPeakAllocation -count=1 -v
LOCK_MEMORY_MEASURE=1 GOFLAGS=-buildvcs=false go test ./pkg -run TestLockMemory -count=1 -timeout 30m -v
```

All must exit 0. Then every line must print `ok`:

```
grep -q 'tasks/{id}/lock' README.md && echo ok
grep -q 'lock-enabled' README.md && echo ok
grep -q 'lock-timeout' README.md && echo ok
grep -q 'lock_job' README.md && echo ok
grep -q 'index_age_seconds' README.md && echo ok
grep -q 'as_of' README.md && echo ok
for code in LOCK_HELD LOCK_CONFLICT LOCK_ID_MISMATCH MISSING_FRONTMATTER LOCK_UPSTREAM_FAILED INVALID_BODY NOT_FOUND; do grep -q "$code" README.md || { echo "missing $code"; exit 1; }; done && echo ok
awk '/^## /{sec=$0} /tasks\/\{id\}\/lock/{print sec}' CHANGELOG.md | grep -qx '## Unreleased' && echo ok
```

Before you finish, re-run `<verification>` and confirm it passes; walk AC8 against the change. Quote the flag-on peak, the flag-off peak, the retained delta and the bytes-per-row printed by `TestLockMemory` in your final report.
</verification>
