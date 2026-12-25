// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	lib "github.com/bborbe/agent"
	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"

	"github.com/bborbe/vault-api/pkg/publisher"
)

//counterfeiter:generate -o ../mocks/emitter.go --fake-name Emitter . Emitter

// Emitter publishes one change event per task file that differs between two
// commits.
//
// It is the pull-side producer: the write handlers cover mutations vault-api
// itself performed, and this covers everything else — Obsidian on the Mac,
// vault-ui, git-ai-sync — which is what lets the controller's git scan retire.
// Only task files are published; a goals-only pull emits nothing.
type Emitter interface {
	// Emit publishes the change events for oldHead..newHead. A read or publish
	// failure is returned so the caller can leave its baseline unadvanced and retry
	// the same diff; content that does not parse is skipped and logged, because the
	// same bytes will not become parseable on the next tick.
	Emit(ctx context.Context, oldHead string, newHead string) error
}

// NewEmitter creates an Emitter over the vault described by cfg.
func NewEmitter(cfg Config, differ Differ, taskPublisher publisher.TaskPublisher) Emitter {
	// TasksDir arrives from a CLI flag and is compared against git paths, which are
	// always slash-separated and clean. Normalizing once here means a trailing slash
	// or a "./" prefix cannot silently stop every path from matching.
	cfg.TasksDir = path.Clean(filepath.ToSlash(strings.TrimSpace(cfg.TasksDir)))
	return &emitter{cfg: cfg, differ: differ, publisher: taskPublisher}
}

type emitter struct {
	cfg       Config
	differ    Differ
	publisher publisher.TaskPublisher
}

func (e *emitter) Emit(ctx context.Context, oldHead string, newHead string) error {
	// A missing baseline means there is no previous commit to diff against — the
	// startup case, where every task already exists and nothing has changed.
	if oldHead == "" || newHead == "" || oldHead == newHead {
		return nil
	}
	changes, err := e.differ.Diff(ctx, oldHead, newHead)
	if err != nil {
		return err
	}
	// A move into the archive arrives as a delete of the live path plus an add
	// of the archive path carrying the same task identifier. The executor needs
	// no event for a finished task moved as it was: the task is already terminal,
	// so it is never spawned, an upsert for the archive path would re-add a dead
	// view entry, and a tombstone per moved page would flood the task topic
	// (36,341 moves in the agent vault). Collect the identifier, path and
	// terminal flag of the pages added under archive/ in this diff so the
	// matching live-path tombstone is suppressed; the archive add itself is
	// skipped as a non-task path. Only that small record is kept — a bulk move
	// adds tens of thousands of pages and their bodies must not stay in memory.
	archivedAdded := map[lib.TaskIdentifier]archivedAdd{}
	oldDeleted := map[string]deletedLive{}
	if e.hasDeletedLiveTask(changes) {
		var err error
		archivedAdded, err = e.archivedAddedTasks(ctx, changes, newHead)
		if err != nil {
			return err
		}
		oldDeleted, err = e.preloadDeletedLiveTasks(ctx, changes, oldHead)
		if err != nil {
			return err
		}
	}
	ordered := deletionsFirst(changes)
	// Two passes: every tombstone of the batch goes out before any upsert. A
	// tombstone published after an upsert of the same key removes that task from
	// a compacted view — a rename (delete + add sharing one identifier), two files
	// swapping identifiers, or an added file taking over a key another file just
	// left would all lose a live task if the passes were interleaved per file.
	// A moved-and-finished page's final upsert is deferred past the tombstone
	// pass too, so no tombstone can follow it and erase it from the view.
	movedFinal := make([]movedFinalEvent, 0)
	for _, change := range ordered {
		if err := e.taskStep(ctx, change, oldHead, newHead, func(
			ctx context.Context, change Change, oldHead, newHead string,
		) error {
			return e.emitTombstone(
				ctx, change, oldHead, newHead, archivedAdded, oldDeleted, &movedFinal,
			)
		}); err != nil {
			return err
		}
	}
	for _, event := range movedFinal {
		if err := e.publisher.PublishChanged(ctx, event.task); err != nil {
			return errors.Wrapf(
				ctx, err, "publish final state of moved task %s failed", event.path,
			)
		}
	}
	for _, change := range ordered {
		if err := e.taskStep(ctx, change, oldHead, newHead, e.emitUpsert); err != nil {
			return err
		}
	}
	return nil
}

// movedFinalEvent is one deferred final upsert for a page moved into the archive
// and finished in the same commit; it is published after every tombstone.
type movedFinalEvent struct {
	path string
	task lib.Task
}

// taskStep runs one pass's action for one change, skipping non-task paths and
// stopping promptly on shutdown: each action publishes, which can block on the
// broker, and draining the whole diff after cancellation helps no one.
func (e *emitter) taskStep(
	ctx context.Context,
	change Change,
	oldHead string,
	newHead string,
	action func(context.Context, Change, string, string) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !e.isTaskPath(change.Path) {
		return nil
	}
	return action(ctx, change, oldHead, newHead)
}

// hasDeletedLiveTask reports whether the diff deletes a live top-level task
// page. Only such a delete consults the archived-added identifiers, so a diff
// that merely adds archive pages pays no git read per page.
func (e *emitter) hasDeletedLiveTask(changes []Change) bool {
	for _, change := range changes {
		if change.Status == ChangeDeleted && e.isTaskPath(change.Path) {
			return true
		}
	}
	return false
}

// archivedAdd is the small record kept for one page added under
// <tasksDir>/archive/ in a diff: where to re-read it and whether its status is
// terminal. The page body is not retained.
type archivedAdd struct {
	path     string
	terminal bool
}

// archivedAddedTasks returns the pages added under <tasksDir>/archive/ in this
// diff, keyed by identifier and read from newHead. A move into the archive keeps
// the page's identifier, so a deleted live path whose identifier appears here is
// a move, not a deletion. An unparseable archive page yields no record and
// leaves the matching live-path tombstone in place; those are counted and
// reported in one line after the loop, never per page.
func (e *emitter) archivedAddedTasks(
	ctx context.Context,
	changes []Change,
	newHead string,
) (map[lib.TaskIdentifier]archivedAdd, error) {
	paths := e.matchedArchiveAdds(changes)
	if len(paths) == 0 {
		return map[lib.TaskIdentifier]archivedAdd{}, nil
	}
	added := make(map[lib.TaskIdentifier]archivedAdd, len(paths))
	skipped := 0
	for start := 0; start < len(paths); start += archiveReadChunk {
		end := min(start+archiveReadChunk, len(paths))
		contents, err := e.readAddedArchivePages(ctx, newHead, paths[start:end])
		if err != nil {
			return nil, err
		}
		chunkSkipped, err := e.addArchiveChunk(ctx, paths[start:end], contents, added)
		if err != nil {
			return nil, err
		}
		skipped += chunkSkipped
	}
	if skipped > 0 {
		glog.Warningf(
			"skip %d added archive page(s) while matching moves at %s",
			skipped,
			newHead,
		)
	}
	return added, nil
}

// matchedArchiveAdds returns the archive pages added in this diff whose
// filename matches a deleted live page: only those can be a move into the
// archive, so every other archive add pays no read. The identifier check for a
// terminal old page still needs the archived content (a hand move may change
// the identifier and must tombstone the old key), so the matched pages are read
// in batches.
func (e *emitter) matchedArchiveAdds(changes []Change) []string {
	deletedLive := make(map[string]struct{})
	for _, change := range changes {
		if change.Status == ChangeDeleted && e.isTaskPath(change.Path) {
			deletedLive[path.Base(change.Path)] = struct{}{}
		}
	}
	paths := make([]string, 0, len(deletedLive))
	for _, change := range changes {
		if change.Status != ChangeAdded || !e.isArchivePath(change.Path) {
			continue
		}
		if _, matched := deletedLive[path.Base(change.Path)]; !matched {
			continue
		}
		paths = append(paths, change.Path)
	}
	return paths
}

// addArchiveChunk parses one chunk of added archive pages into added and
// returns how many did not parse.
func (e *emitter) addArchiveChunk(
	ctx context.Context,
	paths []string,
	contents map[string][]byte,
	added map[lib.TaskIdentifier]archivedAdd,
) (int, error) {
	skipped := 0
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		task, err := e.taskFromContent(ctx, p, contents[p])
		if err != nil {
			skipped++
			continue
		}
		added[task.TaskIdentifier] = archivedAdd{
			path:     p,
			terminal: taskIsTerminal(task),
		}
	}
	return skipped, nil
}

// archiveReadChunk bounds how many page bodies are held while a bulk move is
// read, so peak memory is O(chunk) rather than O(pages).
const archiveReadChunk = 256

// deletedLive is the small record preloaded for one deleted live page: its
// identifier and whether its old status was terminal. The body is dropped.
type deletedLive struct {
	id       lib.TaskIdentifier
	terminal bool
}

// preloadDeletedLiveTasks reads the old side of every deleted live task in
// batches when the Differ supports it, so a bulk move does not spawn one git
// show per deleted page in the tombstone pass. Only identifier and terminal
// flag are kept. An unparseable page is left out and the tombstone pass falls
// back to readTask for it.
func (e *emitter) preloadDeletedLiveTasks(
	ctx context.Context,
	changes []Change,
	oldHead string,
) (map[string]deletedLive, error) {
	batch, ok := e.differ.(BatchReader)
	if !ok {
		return nil, nil
	}
	paths := make([]string, 0)
	for _, change := range changes {
		if change.Status == ChangeDeleted && e.isTaskPath(change.Path) {
			paths = append(paths, change.Path)
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	tasks := make(map[string]deletedLive, len(paths))
	for start := 0; start < len(paths); start += archiveReadChunk {
		end := min(start+archiveReadChunk, len(paths))
		contents, err := batch.ReadManyAt(ctx, oldHead, paths[start:end])
		if err != nil {
			return nil, errors.Wrapf(ctx, err, "read deleted live pages failed")
		}
		for _, p := range paths[start:end] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			task, err := e.taskFromContent(ctx, p, contents[p])
			if err != nil {
				continue
			}
			tasks[p] = deletedLive{
				id:       task.TaskIdentifier,
				terminal: taskIsTerminal(task),
			}
		}
	}
	return tasks, nil
}

// readAddedArchivePages reads the matched archive pages in one batch when the
// Differ supports it, falling back to one ReadAt per page.
func (e *emitter) readAddedArchivePages(
	ctx context.Context,
	newHead string,
	paths []string,
) (map[string][]byte, error) {
	if batch, ok := e.differ.(BatchReader); ok {
		contents, err := batch.ReadManyAt(ctx, newHead, paths)
		if err != nil {
			return nil, errors.Wrapf(ctx, err, "read added archive pages failed")
		}
		return contents, nil
	}
	contents := make(map[string][]byte, len(paths))
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		content, err := e.differ.ReadAt(ctx, newHead, p)
		if err != nil {
			return nil, errors.Wrapf(ctx, err, "read added archive page %s failed", p)
		}
		contents[p] = content
	}
	return contents, nil
}

// taskIsTerminal reports whether a task's own frontmatter carries a terminal
// status (completed or aborted). A move into the archive is silent only when
// the task's last published state was already terminal: a page moved and
// finished in the same commit needs one final event or the compacted view keeps
// its last non-terminal state as a ghost entry.
func taskIsTerminal(task lib.Task) bool {
	value, ok := task.Frontmatter["status"]
	if !ok || value == nil {
		return false
	}
	status, ok := domain.NormalizeTaskStatus(fmt.Sprint(value))
	return ok && IsTerminalStatus(string(status))
}

// emitTombstone publishes the tombstones a change implies: the identifier of a
// deleted file, and the previous identifier of a modified file whose identifier
// changed. An added file implies none. A deleted live path whose identifier is
// added under archive/ in the same diff is a move into the archive and
// publishes nothing.
func (e *emitter) emitTombstone(
	ctx context.Context,
	change Change,
	oldHead string,
	newHead string,
	archivedAdded map[lib.TaskIdentifier]archivedAdd,
	oldDeleted map[string]deletedLive,
	movedFinal *[]movedFinalEvent,
) error {
	if change.Status != ChangeDeleted && change.Status != ChangeModified {
		return nil
	}
	if change.Status == ChangeDeleted {
		if preloaded, found := oldDeleted[change.Path]; found {
			return e.emitDeletedTombstone(
				ctx, change, newHead, preloaded.id, preloaded.terminal, archivedAdded, movedFinal,
			)
		}
	}
	task, ok, err := e.readTask(ctx, change, oldHead, newHead)
	if err != nil || !ok {
		return err
	}
	if change.Status == ChangeModified {
		return e.tombstoneOldKey(ctx, change, oldHead, task.TaskIdentifier)
	}
	return e.emitDeletedTombstone(
		ctx, change, newHead, task.TaskIdentifier, taskIsTerminal(task), archivedAdded, movedFinal,
	)
}

// emitDeletedTombstone handles a deleted live page: a move into the archive of a
// page already terminal publishes nothing; a page moved and finished in the same
// commit queues one final upsert (published after the tombstone pass); anything
// else tombstones the identifier.
func (e *emitter) emitDeletedTombstone(
	ctx context.Context,
	change Change,
	newHead string,
	id lib.TaskIdentifier,
	terminal bool,
	archivedAdded map[lib.TaskIdentifier]archivedAdd,
	movedFinal *[]movedFinalEvent,
) error {
	if archived, moved := archivedAdded[id]; moved {
		if terminal || !archived.terminal {
			return nil
		}
		content, err := e.differ.ReadAt(ctx, newHead, archived.path)
		if err != nil {
			return errors.Wrapf(
				ctx, err, "read added archive page %s failed", archived.path,
			)
		}
		finalTask, err := e.taskFromContent(ctx, archived.path, content)
		if err != nil {
			return errors.Wrapf(
				ctx, err, "parse added archive page %s failed", archived.path,
			)
		}
		*movedFinal = append(*movedFinal, movedFinalEvent{path: change.Path, task: finalTask})
		return nil
	}
	if err := e.publisher.PublishDeleted(ctx, id); err != nil {
		return errors.Wrapf(ctx, err, "publish %s %s failed", change.Status, change.Path)
	}
	return nil
}

// emitUpsert publishes the current state of an added or modified file.
func (e *emitter) emitUpsert(
	ctx context.Context,
	change Change,
	oldHead string,
	newHead string,
) error {
	if change.Status == ChangeDeleted {
		return nil
	}
	task, ok, err := e.readTask(ctx, change, oldHead, newHead)
	if err != nil || !ok {
		return err
	}
	if err := e.publisher.PublishChanged(ctx, task); err != nil {
		return errors.Wrapf(ctx, err, "publish %s %s failed", change.Status, change.Path)
	}
	return nil
}

// readTask reads and parses the side of a change its event describes. It
// reports ok=false, with no error, for content that does not parse.
func (e *emitter) readTask(
	ctx context.Context,
	change Change,
	oldHead string,
	newHead string,
) (lib.Task, bool, error) {
	content, err := e.content(ctx, change, oldHead, newHead)
	if err != nil {
		// A read failure is transient — the object store is local, but a concurrent
		// gc or an interrupted fetch can lose it for a moment. Return it so the
		// caller keeps its baseline and retries the same diff, rather than advancing
		// past an event that was never published.
		return lib.Task{}, false, errors.Wrapf(
			ctx, err, "read %s for %s failed", change.Path, change.Status,
		)
	}
	task, err := e.taskFromContent(ctx, change.Path, content)
	if err != nil {
		// Unparseable content is permanent: the same bytes will not parse on the
		// next tick, so skip it and let the batch finish.
		glog.Warningf("skip %s %s: %v", change.Status, change.Path, err)
		return lib.Task{}, false, nil
	}
	return task, true, nil
}

// tombstoneOldKey publishes a tombstone for the identifier a modified file
// carried at oldHead when it differs from the one it carries now.
//
// The topic is compacted and keyed by task identifier, so an address change —
// a slug-addressed file gaining a task_identifier, or a readdress — would
// otherwise leave the old key's last record live forever: every later event
// lands under the new key and nothing supersedes the old one. A consumer view
// replaying the topic then holds a ghost task at whatever state it last had
// (measured 2026-11-08: one such ghost drove 650+ re-spawns of a completed task).
//
// An old side that does not parse yields no identifier and therefore no
// tombstone: the upsert still has to go out, and the same bytes will not parse
// on a retry either.
func (e *emitter) tombstoneOldKey(
	ctx context.Context,
	change Change,
	oldHead string,
	current lib.TaskIdentifier,
) error {
	content, err := e.differ.ReadAt(ctx, oldHead, change.Path)
	if err != nil {
		return errors.Wrapf(ctx, err, "read previous %s failed", change.Path)
	}
	previous, err := e.taskFromContent(ctx, change.Path, content)
	if err != nil || previous.TaskIdentifier == current {
		return nil
	}
	if err := e.publisher.PublishDeleted(ctx, previous.TaskIdentifier); err != nil {
		return errors.Wrapf(
			ctx, err, "publish tombstone for previous key %s of %s failed",
			previous.TaskIdentifier, change.Path,
		)
	}
	return nil
}

// content reads the bytes the event describes. Both sides are read from the
// commit the diff names, never from the working tree: the tree can advance again
// between the diff and this read, and an event must describe the range it claims.
func (e *emitter) content(
	ctx context.Context,
	change Change,
	oldHead string,
	newHead string,
) ([]byte, error) {
	if change.Status == ChangeDeleted {
		return e.differ.ReadAt(ctx, oldHead, change.Path)
	}
	return e.differ.ReadAt(ctx, newHead, change.Path)
}

// deletionsFirst orders tombstones ahead of upserts. A rename arrives as a delete
// of the old path plus an add of the new one, and both resolve to the same task
// identifier; publishing the upsert first and the tombstone second would remove
// the task from a compacted consumer view.
func deletionsFirst(changes []Change) []Change {
	ordered := make([]Change, 0, len(changes))
	for _, change := range changes {
		if change.Status == ChangeDeleted {
			ordered = append(ordered, change)
		}
	}
	for _, change := range changes {
		if change.Status != ChangeDeleted {
			ordered = append(ordered, change)
		}
	}
	return ordered
}

// isTaskPath reports whether path is a live top-level task page: a .md file
// directly under tasksDir. Pages under tasksDir/archive/ (and any other nested
// folder) are not task paths: an archive move is a storage-layout change of a
// finished page, not a task change the executor needs.
func (e *emitter) isTaskPath(path string) bool {
	prefix := e.cfg.TasksDir + "/"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, ".md") {
		return false
	}
	rest := path[len(prefix):]
	return rest != "" && !strings.Contains(rest, "/")
}

// isArchivePath reports whether path is an exact archive page under
// tasksDir/archive/YYYY/MM/DD/<name>.md — the same layout the archive table and
// the changed-set mapper accept. A malformed nested path is ignored everywhere,
// so it never suppresses a tombstone.
func (e *emitter) isArchivePath(path string) bool {
	_, _, ok := parseArchivePath(e.cfg.TasksDir, path)
	return ok
}

// taskFromContent mirrors the controller's own conversion, so a consumer sees the
// same payload shape from either producer: the frontmatter map verbatim, the body
// without its frontmatter block, and the vault slug stamped on the event.
func (e *emitter) taskFromContent(
	ctx context.Context,
	path string,
	content []byte,
) (lib.Task, error) {
	frontmatter, err := storage.ParseFrontmatterMap(ctx, content)
	if err != nil {
		return lib.Task{}, err
	}
	id := taskIdentifierFrom(frontmatter, path)
	if id == "" {
		return lib.Task{}, errors.Errorf(ctx, "no task identifier derivable from %s", path)
	}
	return lib.Task{
		TaskIdentifier: lib.TaskIdentifier(id),
		Vault:          e.cfg.VaultName,
		Frontmatter:    lib.TaskFrontmatter(frontmatter),
		Content:        lib.TaskContent(body(content)),
	}, nil
}

// taskIdentifierFrom prefers the file's own task_identifier and falls back to the
// path slug, the same derivation the index uses, so a published event and a
// served task agree on identity for a file that carries no identifier.
func taskIdentifierFrom(frontmatter map[string]any, path string) string {
	if value, ok := frontmatter["task_identifier"]; ok {
		if id, ok := value.(string); ok && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	return slugify(strings.TrimSuffix(filepath.Base(path), ".md"))
}

// body returns content with its frontmatter block removed.
func body(content []byte) string {
	s := string(content)
	const delimiter = "---"
	if !strings.HasPrefix(s, delimiter) {
		return s
	}
	rest := strings.TrimPrefix(s, delimiter)
	rest = strings.TrimPrefix(rest, "\r\n")
	rest = strings.TrimPrefix(rest, "\n")
	index := strings.Index(rest, "\n"+delimiter)
	if index == -1 {
		return s
	}
	rest = rest[index+len("\n"+delimiter):]
	rest = strings.TrimPrefix(rest, "\r\n")
	rest = strings.TrimPrefix(rest, "\n")
	return rest
}
