---
status: completed
summary: Emitter change implemented by hand on the branch in commit 2cc93a9 (pkg/emitter.go top-level task paths only, tombstone suppressed when the same diff adds an archive page with that identifier; 13 Emit specs + real git fixture test pass) — no cluster build needed.
spec: [003-archive-task-index]
created: "2026-12-24T14:40:00Z"
queued: "2026-12-24T14:40:00Z"
---

# Archive moves: no task event for a move into the archive, one upsert for a move back

<summary>
- A page moved into `<tasks_dir>/archive/YYYY/MM/DD/` publishes no task event: the executor never spawns a finished task, an upsert for the archive path would re-add a dead view entry, and a tombstone per moved page would flood the task topic.
- A page moved back from the archive to the live folder publishes exactly one upsert for the live path; the archive delete publishes nothing.
- Paths under `<tasks_dir>/archive/` and any other nested folder are not task paths.
- Every case is covered by an event-count test.
</summary>

<objective>
Change the pull-side change emitter (`pkg/emitter.go`) so that archiving a finished task page produces no task event and reopening it produces exactly one upsert, and prove each case with tests that assert the event counts.
</objective>

<context>
Read CLAUDE.md for project conventions.

Repo facts verified for this work:
- The pull-side emitter is `pkg/emitter.go` (`Emitter`, `NewEmitter`, `Emit`, `emitTombstone`, `emitUpsert`, `deletionsFirst`, `isTaskPath`, `taskFromContent`). The diff comes from `pkg/changes.go` (`git diff-tree -r --no-commit-id --name-status -z old new`; a rename entry is split into `ChangeDeleted` old path + `ChangeAdded` new path).
- `pkg/emitter_test.go` has `fakeDiffer` (`readAtByHeadPath` answers per commit and path) and `fakePublisher` (records `changed` and `deleted`). `pkg/changes_test.go` has a real git fixture (`git`, `write`, `commit`, `vaultPath`).
- The Ginkgo suite entry point is `TestVaultApi` in `pkg/vaultapi_suite_test.go`.
- The branch head already carries an implementation of this prompt (`pkg/emitter.go`, `pkg/emitter_test.go`, `pkg/changes_test.go`): verify it against every requirement below, fix any gap, and keep the tests passing.

Read before changing anything: `pkg/emitter.go`, `pkg/emitter_test.go`, `pkg/changes.go`, `pkg/changes_test.go`.
</context>

<requirements>
1. `isTaskPath` accepts only live top-level task pages: `<tasksDir>/<name>.md` where `<name>` has no `/`. Paths under `<tasksDir>/archive/` and any other nested folder are skipped by both the tombstone and the upsert passes.
2. A commit that deletes a live task page and adds `<tasksDir>/archive/YYYY/MM/DD/<name>.md` carrying the same `task_identifier` publishes no event (0 changed, 0 deleted). This holds when the page content also changes in the same move; when the archived copy carries a different identifier the old identifier is tombstoned (1 deleted, 0 changed); when the archived copy does not parse the tombstone is kept (1 deleted, 0 changed).
3. A move back from the archive to the live folder publishes exactly one upsert for the live path and no tombstone, in one commit (delete archive + add live) or split over two (the archive delete publishes nothing, the live add publishes one upsert).
4. A move into the archive split over two commits publishes nothing for the archive add and one tombstone for the later live delete.
5. Changes confined to `archive/` publish nothing. A deleted live page with no archive copy in the diff still publishes one tombstone. A live page moved into the archive and recreated live in the same diff publishes the live upsert and no tombstone.
6. Tests assert the event counts (changed and deleted slices) for every case above in `pkg/emitter_test.go`, plus one real `git diff-tree` fixture in `pkg/changes_test.go` that moves a page into the archive and back through `GitDiffer` + `Emitter` (0 events for the move, 1 upsert for the move back).
</requirements>

<constraints>
- No new configuration, route, or exported API beyond what the spec names.
- Errors are wrapped with `github.com/bborbe/errors`; tests are Ginkgo v2 / Gomega.
- Keep new functions under the `.golangci.yml` funlen 80 / gocognit 20 limits.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` — must pass.

Run `go test -mod=mod ./pkg -run TestVaultApi -ginkgo.focus="Emitter" -ginkgo.v` — must report the archive-move cases passed with their event counts.

Run `go test -mod=mod ./pkg -run TestVaultApi -ginkgo.focus="GitDiffer" -ginkgo.v` — must pass, including the real move-into-archive and move-back case.
</verification>
completed: "2026-12-24T14:25:00Z"
