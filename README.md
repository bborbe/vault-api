# vault-api

Typed read API over an Obsidian vault working tree. It serves typed tasks and goals from an in-memory index instead of one Markdown read per file, using `vault-cli`'s domain types rather than a parallel model.

## Endpoints

| Endpoint | Purpose |
|---|---|
| `GET /api/v1/tasks` | List tasks; filters `vault`, `assignee`, `status`, `phase`, `goal`, `cluster`, `task_type`, `short_id`, `updated_since`, `flag`, `due` — `status`, `phase` and `task_type` accept repeated or CSV values, unioned |
| `GET /api/v1/tasks/{id}` | One task by `task_identifier` or filename slug; 422 when its frontmatter is invalid |
| `GET /api/v1/assignees` | Every distinct assignee across the served vaults, plus whether any task is unassigned; filter `vault` (repeated or CSV) |
| `GET /api/v1/goals` | List goals |
| `GET /api/v1/goals/{id}` | One goal by `goal_identifier` or filename slug |
| `GET /api/v1/goals/{id}/content` | One goal as typed `{frontmatter, body}` — the parsed frontmatter keys and the body after the closing `---` fence, never the raw file. `?vault=<name>` serves that vault's page; an unqualified id held by exactly one vault still serves, while one held by more than one vault answers `409 {"error":"ambiguous_name","vaults":[…]}` naming the candidates, and an unknown vault answers 404 `unknown_vault` |
| `GET /api/v1/topics/{id}/content` | One topic as `{frontmatter, body, members}` — `members` is the page's declared `## Goals` section parsed server-side, in all three shapes the vault writes (wikilink, plain scalar, nested item). `?vault=<name>` serves that vault's page; an unqualified id held by exactly one vault still serves, while one held by more than one vault answers `409 {"error":"ambiguous_name","vaults":[…]}` naming the candidates, and an unknown vault answers 404 `unknown_vault` |
| `GET /api/v1/claims` | List claims; filter `holder` |
| `GET/POST/DELETE /api/v1/tasks/{id}/claim` | Read, acquire or release a task claim |
| `GET/POST/DELETE /api/v1/repos/{owner}/{repo}/claim` | Read, acquire or release a repository claim |
| `GET/POST/DELETE /api/v1/repos/{owner}/{repo}/pulls/{number}/claim` | Read, acquire or release a per-pull-request claim |
| `POST /api/v1/tasks/{id}/lock` | Take the lock inside a task file through git-rest; body `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until`, `lock_keys`; 200 answers `task_id`, `path`, `lock_id`, `lock_valid_until`, `status`, `phase`, `head_sha`; off by default (`--lock-enabled`), 404 when off |
| `GET /api/v1/tasks/{id}/lock` | Read the lock fresh from the remote (git-rest's real fetch); 200 answers `task_id`, `path`, `lock_id`, `lock_valid_until`, `lock_job`, `status`, `phase`, `head_sha`; empty `lock_id`/`lock_valid_until`/`lock_job` when unlocked, empty `status`/`phase` when the page lacks them; no derived boolean |
| `DELETE /api/v1/tasks/{id}/lock?lock_id=<id>` | Release the holder's lock through git-rest |
| `GET /api/v1/locks` | Every live lock from the primary index with its task, holder, expiry and keys (requires `--lock-enabled=true`; answers 404 when disabled) |
| `GET /readiness` | 200 with `vault`, `index_age_seconds`, `tree_age_seconds`, `head`, `warnings` (plus `write_stall` / `write_stall_reason` when the git-rest write path is stalled, which does **not** change the status); 503 until the first index build, and again whenever either freshness signal leaves `--stale-after`. `?vault=<name>` scopes the answer to one named vault (the primary or an attached vault) |
| `GET /healthz`, `/metrics`, `/setloglevel/{level}`, `/gc` | Fleet admin endpoints |

`GET /metrics` exposes `vault_api_build_info{version="<resolved>"} 1`, where the version is the link-time version, otherwise `BUILD_GIT_VERSION`, otherwise `dev`.

The task-file lock routes, their flags, reply shapes and error codes are described in [Task file lock](#task-file-lock).

List responses carry `items`, `total`, `warnings`, `index_age_seconds` and `vaults`. A file whose frontmatter does not parse, or whose `status`/`phase` is present but not a known value, is excluded from list results and counted in `warnings` — never coerced.

Task, goal and topic projections carry `running` — the page's `running:` frontmatter, a real boolean meaning "a session should be alive on this page". Start sets it, so does setting an operator flag (see Writes), Stop clears it, and a fleet tick reopens any row carrying it that has no live session, flagged or not. It is served so that tick reads the positive signal from the index instead of re-parsing every page. A terminal status (`completed` / `aborted`) clears it at write time, so a finished row is never reopened.

Task projections also carry the sweep gate's three fields: `progress_hash` — the sha256 of the page's `# Progress` section body, hex, first 16 characters, and the hash of the empty string when the page has no such section — `met` — the page's ticked-vs-total checkbox tally as `n/m`, or `—` when it declares no boxes — and `declared_wait`, the page's `declared_wait:` frontmatter carried verbatim. `progress_hash` and `met` are derived from the page body; `declared_wait` is frontmatter. They are served so the sweep gate reads one list instead of one page body per tracked row — an N+1 measured at ~16 ms of CPU per admitted row on top of a ~0.85 s list. The page index drops every body it parses, so each task page is read once more at BUILD time; the list route reads nothing, and `pkg/handler/speed_guard_test.go` pins that at 500 ms over 100,000 tasks.

`vaults` names every vault this instance serves — the primary first, then each attached vault. It exists because a list query cannot express **coverage**: a vault this instance does not index and a vault it does index but which has no matching rows both answer with `items: []`. A consumer joining its own configured set against `vaults` is the only way to tell "no source for that vault" from "nothing in that vault". It is the *configured* set, not a liveness claim — an attached vault whose last build failed, or whose first build is still running, still appears, so read `/readiness`'s `unavailable_vaults` and `indexing_vaults` for the freshness half.

`GET /api/v1/claims` is the one list that reads live rather than from the index, so its envelope is `items`, `total` and `skipped` instead: there is no index whose age could describe a claim, and reporting one would be a number a caller might gate on. `skipped` counts refs under the `claims/` prefix that are not addressable claims — the redrive streak keys are counters, never acquired or released. A claim carries `scope`, `id`, `holder`, `task_id`, `lease_until`, `renew_before` and `lease_token`, and never the transport key: a caller addresses a claim by `scope` and `id`, which is what the renew and release routes accept.

## Task file lock

The task-file lock surface is off by default: `--lock-enabled` (env `LOCK_ENABLED`, default `false`) registers `POST`/`GET`/`DELETE /api/v1/tasks/{id}/lock` and `GET /api/v1/locks`, and projects lock fields on task rows; when off the routes answer `404`, the index projects no lock fields and no git-rest lock call is made. `--lock-timeout` (env `LOCK_TIMEOUT`, default `60s`, must be > 0) is the HTTP client timeout for take and release, while the check keeps the 10 s git-rest timeout; the lock client never feeds the write-stall tracker.

Take (`POST`) answers `task_id`, `path`, `lock_id`, `lock_valid_until`, `status`, `phase` and `head_sha`; check (`GET`) answers `task_id`, `path`, `lock_id`, `lock_valid_until`, `lock_job`, `status`, `phase` and `head_sha`. `status` and `phase` (and `lock_job` on the check) are relayed from git-rest's answer read at the fetched remote head — git-rest is the source — and are empty only when the task page itself lacks the field (for `lock_job`, when the file has no lock); a git-rest answer missing one of those keys answers `503 LOCK_UPSTREAM_FAILED` rather than inventing an empty value. No derived boolean is returned: the caller decides taken/free on its own clock.

Every lock error body has the shape `{"error":{"code":"...","message":"..."}}`; relayed git-rest error bodies keep their fields verbatim. Relayed git-rest codes keep their vocabulary (`LOCK_HELD`, `LOCK_CONFLICT`, `LOCK_ID_MISMATCH`, `MISSING_FRONTMATTER`); vault-api's own codes are `INVALID_BODY`, `NOT_FOUND` and `LOCK_UPSTREAM_FAILED`. A failed read or upstream failure is never reported as free or taken. The endpoint contract is [git-rest's lock contract](https://github.com/bborbe/git-rest/blob/master/docs/locks.md).

`GET /api/v1/locks` is served from the primary index with no git-rest call and no per-request disk read. Its envelope is `items`, `total`, `vault`, `head`, `index_age_seconds` and `as_of`; each item carries `task_id`, `title`, `path`, `lock_cluster`, `lock_job`, `lock_id`, `lock_valid_until` and `lock_keys` (always `[]`, never `null`), sorted by `path`. A row is listed when `lock_id` is non-empty and its lock is live on vault-api's injected clock with git-rest's 2-minute margin: `lock_valid_until` absent or unparseable counts as live (fail closed), `lock_valid_until + 2 minutes >= now` counts as live, anything earlier is omitted. `as_of` is the RFC3339 instant the index was last confirmed and `index_age_seconds` counts from it.

## Writes

| Endpoint | Purpose |
|---|---|
| `PATCH /api/v1/tasks/{id}` | Partial frontmatter update; a `body` key replaces the markdown body in the same write |
| `PATCH /api/v1/tasks/{id}/phase`, `…/status` | Move a task through the same transition graph the typed read reports |
| `POST /api/v1/tasks/{id}/approve` | Record an approval (approver, instant, phase, owner when missing) |
| `PUT /api/v1/tasks/{id}/content` | Replace the markdown body, frontmatter byte for byte |
| `POST /api/v1/tasks`, `…/{id}/readdress`, `…/{id}/answers` | Create, re-address, answer |
| `DELETE /api/v1/tasks/{id}/fields/{key}` | Clear one frontmatter key |
| `PATCH`, `approve`, `DELETE-field` on `/api/v1/goals/{id}` and `/api/v1/topics/{id}` | The same write verbs for goals and topics |

**Flag and `running`** (tasks, goals and topics):

- `PATCH` with a set `flag` (`true`, `"true"` or `"yes"`) records `flag_set_by: operator` and `flag_set_at`, and sets `running: true` in the same page write, even if the request says `running: false`. A task `PATCH` that names its own `flag_set_by` keeps it; only `operator` and `legacy` set `running`.
- `PATCH {"flag": false}` removes `flag_set_by` and `flag_set_at` and leaves `running` untouched. `{"flag": false, "running": false}` unflags and stops in one write.
- `DELETE …/fields/flag` removes the flag and its provenance and leaves `running` untouched.
- `POST /api/v1/tasks` (create or terminal reopen) with a set `flag` and `flag_set_by` `operator` or `legacy` also writes `running: true`; any other or missing `flag_set_by` leaves `running` as sent.
- A page whose resulting status is `completed` or `aborted` gets only the flag and provenance; a `running` key still on it is removed. `hold` does get `running: true`.

Every task write accepts `?vault=<name>`, which names the vault the id must be resolved in. It is what lets a multi-vault instance write a task held by an attached vault: the id is resolved inside that ONE vault, so a write can never land in another vault that happens to hold the same identifier, and an id the named vault does not hold answers `404` rather than falling back to the primary. An omitted `vault` means the primary vault — the only vault a single-vault deployment serves.

An attached-vault write needs a writer for that vault's tree, which only `LOCAL_WRITE=true` supplies; a git-rest instance addresses one repository, so it answers `503 {"error":"vault_write_unavailable"}` instead of committing the page into the primary's repository. Creating a task in a named non-primary vault is likewise refused, and a `?ref=` committed read is primary-only.

## Archived task pages

Task pages under `<tasks_dir>/archive/YYYY/MM/DD/` are archived task pages. Each archived task page resolves by its `task_identifier`, title and slug on `GET /api/v1/tasks/{id}` and on the write routes, and answers with its archived path.

Archived finished pages (`completed` or `aborted`) are excluded from `GET /api/v1/tasks` — from `items`, `total` and the list cache — so a vault whose archive holds only finished pages answers the same list body as the same vault without the archive folder. An archived page that is not finished is listed with its archived path until its first write heals it back into the live tasks folder.

Archived task pages are scanned into a small lookup table at build time. Until that archive scan has succeeded (including while the `<tasks_dir>/archive` path is unreadable or is not a directory), a lookup that misses the live rows answers `503 {"error":"archive_index_unavailable"}` rather than `404`, and a create answers `503` and writes nothing; reopen and readdress fail closed the same way.

Two gauges report archive health: `vault_api_archive_unreadable_pages` counts archived pages whose frontmatter could not be parsed or whose status is unknown, and `vault_api_archive_nonterminal_pages` counts readable archived pages whose status is neither `completed` nor `aborted`.

A write addressed to an archived task moves the page back to the live tasks folder first — it writes the live page and then deletes the archived copy — and only then rewrites it. A non-terminal archived page is healed back into the live tasks folder by its first write or reopen. A create without `reopen: "terminal"` is refused with `409 task_exists` naming the archived path, and a reopen of a terminal archived page answers `200` with `reopened: true`. If the live write succeeds but deleting the archived copy fails, the write answers `500 {"error":"archive_move_failed","archived_path":"<archived path>"}` naming the copy that remains, and the next write removes the leftover copy.

## Readiness

`GET /readiness` answers `200` only while **all three** hold, and `503` otherwise:

1. the last build succeeded — a failed rebuild leaves the previous index serving but clears the flag, and the next good build restores it;
2. `index_age_seconds` — how long since the index was last confirmed to match the tree — is inside `--stale-after`. Every refresh tick that finds the HEAD unmoved counts as a confirmation, so a steady tree does not age the index;
3. `tree_age_seconds` — how long since `.git/FETCH_HEAD` was written, i.e. since the tree was last fetched from its remote — is inside `--stale-after`. Every `git fetch` rewrites that file, including one that brings nothing new, so its age is the puller's heartbeat. `null` when the tree carries no `FETCH_HEAD` (a clone that was never fetched), in which case this signal is skipped.

The two ages are separate because they fail independently: a rebuild can fail on a live tree, and a tree can freeze under a perfectly healthy loop. The second is what catches a tree nothing advances — a frozen tree and a quiet one both leave the HEAD unmoved, so a pod comparing HEAD to HEAD sees nothing wrong while the tree falls arbitrarily far behind the remote.

`--stale-after` defaults to `5m`, ten times the 30 s `--refresh-interval`; `0` disables the rule, which is what a local run against a tree nothing fetches wants. Because `/readiness` is the `readinessProbe` on every deployment, a pod whose tree stops being fetched leaves its Service endpoints rather than serving stale data — `/healthz` is untouched, so it is never restarted for it.

A stalled git-rest write path is a **separate signal, not a readiness failure**. `write_stall` (with `write_stall_reason`) is set in the `/readiness` body, the `vault_api_gitrest_write_stalled` gauge reads `1` (0 at boot) and a `git-rest write path stalled` warning line is logged when the stall crosses the threshold — `Ready` and the HTTP status are unaffected. Vault-api runs one replica per vault with its index in memory, so a 503 would drain the only Service endpoint and turn a git-rest slowdown into caller timeouts while the pod still serves reads. A round-trip counts as stalled when it ends at or above 8 s, times out, or is still in flight past 8 s; the signal reports stalled only once at least 3 stalled round-trips land inside the 60 s window, so one slow or timed-out call does not raise it. The stall stays reported for the 60 s window after the last stalled round-trip.

`?vault=<name>` scopes the answer to one vault this instance serves: the primary when the name matches its own, otherwise the attached vault with that name. The named body is that vault's own readiness (the same fields, 200 or 503 by its own `ready`), which is how an attached vault's failure becomes visible: the unscoped primary body lists a failing attached vault only by name in `unavailable_vaults`, with no reason and no state fields. A vault whose first build is still running and has not failed is listed in `indexing_vaults` instead: its rows are missing too, but nothing is broken. A name this instance does not serve answers `404 {"error":"unknown_vault","vault":"<name>"}`; an empty, repeated or comma-separated value answers `400 invalid_filter`, and an unknown query parameter answers `400 unknown_filter` — a typo that silently answered for the primary would read exactly like a healthy primary. The `pkg/snapshot.go` export-failure warning line names the failing vault (`vault=<name> index build reads the live working tree: cannot export HEAD …`), so an attached vault's export failure is identifiable in the log too.

The inbound gate and the outbound git-rest credential are separate settings:

- `GATEWAY_SECRET` — when set, every inbound `/api/v1/*` request must carry it in `X-Gateway-Secret`. Empty leaves the inbound gate open.
- `GIT_REST_SECRET` — the secret this instance sends to git-rest in `X-Gateway-Secret` on every write. Empty falls back to `GATEWAY_SECRET`, so a deployment that sets only the legacy variable behaves exactly as before.

They are separate because one variable cannot do both jobs: git-rest refuses a write that carries no secret, while the inbound gate refuses a read that carries no header. Setting the single variable enabled writes but gated every headerless caller; leaving it unset opened reads but broke every write. Set `GIT_REST_SECRET` to the git-rest secret and leave `GATEWAY_SECRET` empty to enable file and claim writes without gating reads. `POST /api/v1/merge` is the one exception: it writes caller-supplied content to an arbitrary vault path and still refuses unless `GATEWAY_SECRET` is set.

> **launchd:** `launchctl kickstart -k` restarts the process from the cached job definition and does **not** re-read the plist, so an environment change is silently ignored. Apply a plist change with `launchctl bootout gui/$UID/<label>` followed by `launchctl bootstrap gui/$UID <plist>`.

## Run

```bash
go run . \
  --vault-path /path/to/vault \
  --vault-name private-personal \
  --event-vault-name personal \
  --tasks-dir "25 Tasks" \
  --goals-dir "24 Goals"
```

`--vault-name` is the display name the read API reports. `--event-vault-name` is the
routing slug stamped on task change events as `lib.Task.Vault`, and it must equal the
`agent-task-controller`'s `VAULT_NAME` and the `agent-task-executor`'s `TASK_VAULT` for
the same vault. A consumer owns a task only when the event's value equals its own, so a
mismatch drops every task this instance publishes as `foreign vault` and nothing is
spawned. Omitted, it falls back to `--vault-name` — correct only where the two names are
the same.

### Persisted index

`--index-snapshot-dir` / `INDEX_SNAPSHOT_DIR` keeps each vault's index across restarts,
as one file per vault (`index-<vault>.gob`). Without it every start is a full build,
during which the boot gate answers `503 {"status":"starting"}`. With it a restart loads the
snapshot and re-reads only the pages the git diff since the snapshot's commit names.

After an **upgrade** the snapshot was written by another build. Its rows are served at once
in the same way, and a full rebuild then replaces them in the background, one vault at a
time, once every attached vault has loaded. Until the log says `index rebuild swapped in for
<vault>`, rows can still carry values the older version computed. The file keeps the older
build's stamp until then, so a restart mid-rebuild serves it again and still rebuilds.

The snapshot is written whenever the published index changes (checked every minute) and
once more on shutdown. It is used only when all of these hold; otherwise the log says
`index snapshot discarded for <vault>, full build: <reason>`, the file is removed, and a
full build runs:

- its row layout matches. The layout key is derived from the persisted Go types, so a field
  that is added, removed, renamed or retyped invalidates the file by itself, including one
  that arrives with a vault-cli update;
- it names the build that wrote it — the release tag plus the commit Go stamps into the
  binary. A build from a modified tree, or one with no VCS stamp, has no identity and
  neither writes nor reads snapshots;
- its vault configuration (name, path, page dirs, lock setting) matches;
- its commit still exists in the vault repository;
- the change set since it names at most 20 % of the vault's pages.

A warm start logs `index snapshot loaded for <vault> at <commit>, catch-up applied <n>
page(s)`. On a cluster, point the directory at the instance's persistent volume, next to
the event baseline.

## Build

```bash
make test
make precommit
```

The image is `docker.io/bborbe/vault-api`; `make build upload` publishes it from a tagged tree.

### Building on a cluster

`make build BUILD_TARGET=<cluster>` builds the image as a BuildKit Job inside a
Kubernetes cluster instead of on the local Docker daemon, so a machine with no
Docker installed can still publish. `REF` is the git ref the Job clones and
`VERSION` is the tag it pushes; both are required, and `VERSION` has no usable
default because the default resolves to the newest release tag.

```bash
make build BUILD_TARGET=sun REF=$(git rev-parse HEAD) VERSION=<tag>
```

`<tag>` is pushed to `docker.io/bborbe/vault-api`, so it replaces an existing
tag of the same name — use a scratch tag such as `scratch-vault-api-20261103-1`
unless you are deliberately publishing a release.

`BUILD_TARGET` accepts `sun`, `nukedev`, `nukeprod`, or any kubectl context in
the default kubeconfig. The Job clones the repository with a GitHub App
installation token minted from the `git-app` secret in the `build` namespace and
pushes with the `buildkit-push` secret there; override them with
`BUILD_GIT_SECRET` and `BUILD_PUSH_SECRET`. `BUILD_TARGET` left at its default
of `local` keeps the plain `docker build` path unchanged.

