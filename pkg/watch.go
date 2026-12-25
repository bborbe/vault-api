// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/vault-cli/pkg/ops"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"
)

// watchCoalesce is how long the refresh loop waits for a burst of filesystem
// events to go quiet before rebuilding. An editor save can emit several events
// for one logical change, and a rebuild reads the whole tree, so one rebuild per
// burst is what keeps a save from costing a rebuild per event.
const watchCoalesce = 200 * time.Millisecond

// rebuildShutdownWait bounds how long WatchRefresh waits for an in-flight rebuild
// on shutdown. A fresh query can hold the index's build lock for minutes, and the
// process exits either way, so the wait is bounded rather than absolute.
const rebuildShutdownWait = 5 * time.Second

// WatchTargets returns the directories a local-mode instance watches: the same
// task, goal and topic directories the index reads. It is the vault-cli
// pkg/ops.WatchTarget shape, so the watcher is the shared library's rather than a
// second implementation.
func WatchTargets(cfg Config) []ops.WatchTarget {
	dirs := make([]ops.WatchDir, 0, 3)
	if cfg.TasksDir != "" {
		dirs = append(dirs, ops.WatchDir{Dir: cfg.TasksDir, Kind: "task"})
	}
	if cfg.GoalsDir != "" {
		dirs = append(dirs, ops.WatchDir{Dir: cfg.GoalsDir, Kind: "goal"})
	}
	if cfg.TopicsDir != "" {
		dirs = append(dirs, ops.WatchDir{Dir: cfg.TopicsDir, Kind: "topic"})
	}
	return []ops.WatchTarget{{
		VaultPath: cfg.VaultPath,
		VaultName: cfg.VaultName,
		WatchDirs: dirs,
	}}
}

// WatchRefresh runs the local-mode refresh loop: it applies a filesystem event to
// the one page it names, and when it cannot — a failed read, a dropped event, the
// periodic resync — it applies the CHANGED SET since the commit the index content
// corresponds to instead of rebuilding. A full rebuild runs only when no base has
// published yet (startup) or the diff itself fails. onHead is called with the
// working tree's HEAD after each refresh, which is where the change-event feed
// advances its baseline.
//
// A full rebuild is never run on this loop: it takes tens of seconds over a large
// vault, and running it here delayed every change behind it. The changed-set
// refresh is what replaced it — it reads only the pages a commit touched, so the
// periodic path no longer pays for the whole tree.
//
// refreshInterval spaces the readiness heartbeat (index.Verify) and bounds the
// resync; a value <= 0 falls back to 30s.
func WatchRefresh(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	targets []ops.WatchTarget,
	refreshInterval time.Duration,
	onHead func(head string),
) error {
	if refreshInterval <= 0 {
		refreshInterval = 30 * time.Second
	}

	changed := make(chan ops.WatchEvent, 16)
	// dropped carries one signal per burst that overflowed changed, so a lost
	// change is announced to consumers as a resync instead of disappearing.
	dropped := make(chan struct{}, 1)
	watchDone := startWatcher(ctx, targets, changed, dropped)
	// Joined on every exit path, so the goroutine is never left unjoined and its
	// error is never silently dropped.
	defer func() {
		if err := joinWatcher(watchDone); err != nil && !stderrors.Is(err, context.Canceled) {
			glog.Warningf("file watcher stopped: %v", err)
		}
	}()

	// Full rebuilds run on their own goroutine. A rebuild over a 15,690-page vault
	// takes ~8-10 s (measured), and running it on this loop held every change
	// behind it: a write arriving mid-rebuild waited out the rest of the rebuild
	// before its row event was published, which is the 15-42 s wait a board write
	// saw. The loop keeps applying changes one page at a time while the rebuild
	// runs, and a rebuild that finds a write committed mid-read abandons its own
	// swap (see Index.publishIfUnmoved), so overlapping them loses nothing.
	requestRebuild, requestRebuildAfterResync, stopRebuilder := startRebuilder(
		ctx,
		index,
		store,
		onHead,
	)
	defer stopRebuilder()

	heartbeat := time.NewTicker(refreshInterval)
	defer heartbeat.Stop()
	// resync bounds how long a missed filesystem event can leave the index stale:
	// the watcher is the fast path, this is the guarantee.
	resync := time.NewTicker(10 * refreshInterval)
	defer resync.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-watchDone:
			// The watcher exited on its own (a closed event channel). Keep serving:
			// the resync ticker still bounds staleness, just far more slowly than a
			// live watch would. watchDone becomes nil, disabling this case.
			watchDone = nil
			if err != nil && !stderrors.Is(err, context.Canceled) {
				glog.Warningf("file watcher stopped, relying on periodic resync: %v", err)
			}
		case ev := <-changed:
			events := drainEvents(changed, ev, maxWatchBatch)
			if !handleChanges(ctx, index, store, events, changed, requestRebuild, onHead) {
				return nil
			}
		case <-dropped:
			if !handleDropped(ctx, index, store, changed, requestRebuildAfterResync, onHead) {
				return nil
			}
		case <-heartbeat.C:
			index.Verify()
		case <-resync.C:
			// The resync is the safety net for a missed event, and the changed set
			// from the indexed head is exactly what it needs: no full read, no
			// abandon race with the writer.
			if !refreshChanged(ctx, index, store, onHead) {
				requestRebuild()
			}
		}
	}
}

// rebuilder runs full index rebuilds off the watcher loop, so a rebuild over a
// large vault never delays a change's row event.
type rebuilder struct {
	index  *Index
	store  storage.PageStorage
	onHead func(head string)
	// resyncAfterBuild records that a queued request must be followed by a resync
	// once a rebuild actually publishes. It survives an abandoned build: a resync
	// over an abandoned one would reload the same stale view again, so the next
	// build that publishes is what announces it.
	resyncAfterBuild bool
}

// run serves rebuild requests until ctx is cancelled. Requests coalesce in the
// cap-1 channel: a queued rebuild reads the whole tree, so a second request adds
// nothing.
func (r *rebuilder) run(ctx context.Context, requests <-chan bool, done chan<- struct{}) {
	defer close(done)
	for {
		select {
		case <-ctx.Done():
			return
		case announce := <-requests:
			if ctx.Err() != nil {
				return
			}
			r.resyncAfterBuild = r.resyncAfterBuild || announce
			r.rebuildOnce(ctx)
		}
	}
}

// rebuildOnce performs one rebuild and publishes the deferred resync when the
// build actually published its set.
func (r *rebuilder) rebuildOnce(ctx context.Context) {
	published := rebuildIndex(ctx, r.index, r.store, r.onHead)
	if r.resyncAfterBuild && published {
		r.index.PublishResync()
	}
	if published {
		r.resyncAfterBuild = false
	}
}

// startRebuilder starts a rebuilder and returns its two request functions plus the
// wait that joins it. A request that must be followed by a resync (one answering a
// dropped event) uses the second function. The wait is bounded — a fresh query can
// hold the index's build lock for minutes, and a shutdown must not wait that out;
// the process exits with the goroutine alive.
func startRebuilder(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	onHead func(head string),
) (request func(), requestWithResync func(), wait func()) {
	requests := make(chan bool, 1)
	done := make(chan struct{})
	worker := &rebuilder{index: index, store: store, onHead: onHead}
	go worker.run(ctx, requests, done)
	send := func(announce bool) {
		select {
		case requests <- announce:
		default:
		}
	}
	return func() { send(false) }, func() { send(true) }, func() {
		select {
		case <-done:
		case <-time.After(rebuildShutdownWait):
			glog.Warningf("watch rebuild still running after the shutdown wait; leaving it")
		}
	}
}

// startWatcher spawns the shared-library file watcher and returns a channel that
// carries its exit. A change sends one signal on changed, reporting a drop on
// dropped when the buffer is full so a burst cannot stall the watcher.
func startWatcher(
	ctx context.Context,
	targets []ops.WatchTarget,
	changed chan<- ops.WatchEvent,
	dropped chan<- struct{},
) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- ops.NewWatchOperation().Execute(ctx, targets, func(ev ops.WatchEvent) error {
			deliverEvent(changed, dropped, ev)
			return nil
		})
	}()
	return done
}

// deliverEvent hands one watcher event to the refresh loop and reports whether it
// was accepted. The buffer is bounded so a burst cannot stall the watcher; what
// makes the bound safe is that a drop is announced on dropped — the loop answers
// it with a resync frame and a rebuild, so a consumer reloads instead of applying
// a stream with a hole in it.
func deliverEvent(
	changed chan<- ops.WatchEvent,
	dropped chan<- struct{},
	ev ops.WatchEvent,
) bool {
	select {
	case changed <- ev:
		return true
	default:
		select {
		case dropped <- struct{}{}:
		default:
		}
		return false
	}
}

// applyOneEvent updates the index for a single task, goal or topic page, returning false when
// the event needs a full rebuild (a delete, an unknown type, or a page that
// could not be read). The read is what keeps the fast path correct: the index
// entry must reflect the file's current bytes, not the event's name alone.
func applyOneEvent(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	ev ops.WatchEvent,
) bool {
	if ev.Event == "deleted" {
		return removeOneEvent(index, ev)
	}
	var dir string
	switch ev.Type {
	case "task":
		dir = index.cfg.TasksDir
	case "goal":
		dir = index.cfg.GoalsDir
	case "topic":
		dir = index.cfg.TopicsDir
	default:
		return false
	}
	if dir == "" {
		return false
	}
	if ev.Type == "task" {
		dateDir, name, archive, ignored := index.taskEventPath(ev)
		if ignored {
			return true
		}
		if archive {
			return applyArchiveOneEvent(ctx, index, dateDir, name)
		}
	}
	page, err := store.ReadPage(ctx, index.cfg.VaultPath, dir, ev.Name)
	if err != nil {
		glog.Warningf(
			"watch: reading %q for an incremental update failed, rebuilding: %v",
			ev.Name,
			err,
		)
		return false
	}
	switch ev.Type {
	case "goal":
		index.UpsertGoal(ctx, page)
	case "topic":
		index.UpsertTopic(ctx, page)
	default:
		// A rename's create can arrive before its delete; drop the moved-from row
		// first so a consumer keyed by identifier sees the delete first.
		index.RemoveTaskMovedFrom(page)
		index.UpsertTask(ctx, page)
	}
	return true
}

// removeOneEvent removes the page a delete event names from the index and
// returns true when it was handled incrementally. A rename reaches the watcher as
// a delete of the old path plus a create of the new one, so this is what makes a
// rename one removal and one upsert instead of a full rebuild.
func removeOneEvent(index *Index, ev ops.WatchEvent) bool {
	switch ev.Type {
	case "task":
		if index.cfg.TasksDir != "" && ev.Path != "" {
			dateDir, name, archive, ignored := index.taskEventPath(ev)
			if ignored {
				return true
			}
			if archive {
				index.RemoveArchivePath(archivePath(index.cfg.TasksDir, dateDir, name))
				return true
			}
		}
		// A page the index rejected has no row to remove, so the invalid
		// bookkeeping is cleared independently of the Remove result.
		index.RemoveTask(ev.Path)
		index.ClearInvalidTask(ev.Name)
	case "goal":
		index.RemoveGoal(ev.Path)
		index.ClearInvalidGoal(ev.Name)
	case "topic":
		index.RemoveTopic(ev.Path)
		index.ClearInvalidTopic(ev.Name)
	default:
		return false
	}
	return true
}

// taskEventPath classifies a task watcher event's vault-relative path: an exact
// archive page yields its date directory and stem (archive=true), a nested path
// under the tasks directory that is not an exact archive page is ignored, and a
// live top-level page or an unknown path leaves the existing handling alone.
func (i *Index) taskEventPath(ev ops.WatchEvent) (
	dateDir, name string,
	archive, ignored bool,
) {
	tasksDir := archiveTasksDir(i.cfg.TasksDir)
	if tasksDir == "" || ev.Path == "" {
		return "", "", false, false
	}
	rel := strings.ReplaceAll(ev.Path, "\\", "/")
	if dateDir, name, ok := parseArchivePath(tasksDir, rel); ok {
		return dateDir, name, true, false
	}
	prefix := tasksDir + "/"
	if !strings.HasPrefix(rel, prefix) {
		return "", "", false, false
	}
	if strings.Contains(strings.TrimPrefix(rel, prefix), "/") {
		return "", "", false, true
	}
	return "", "", false, false
}

// applyArchiveOneEvent upserts one archived page from a filesystem event,
// returning false when the page cannot be read so the caller falls back to the
// changed-set refresh.
func applyArchiveOneEvent(
	ctx context.Context,
	index *Index,
	dateDir, name string,
) bool {
	path := filepath.Join(index.cfg.VaultPath, filepath.FromSlash(dateDir), name+".md")
	entry, outcome := index.readArchiveEntry(ctx, dateDir, name, path)
	switch outcome {
	case archiveReadOK:
		index.upsertArchiveEntry(entry)
		return true
	case archiveReadNotRegular:
		index.RemoveArchivePath(archivePath(index.cfg.TasksDir, dateDir, name))
		return true
	default:
		glog.Warningf(
			"watch: reading archived page %q for an incremental update failed, refreshing",
			path,
		)
		return false
	}
}

// joinWatcher waits for the watcher goroutine to return. A nil channel (the
// watcher already exited and was consumed) returns immediately.
func joinWatcher(done <-chan error) error {
	if done == nil {
		return nil
	}
	return <-done
}

// maxWatchBatch bounds how many queued watcher events one tick applies together,
// so a burst is batched without starving the heartbeat or the resync ticker.
const maxWatchBatch = 64

// drainEvents collects up to max queued watcher events, starting with first, so
// one tick's archive events share a single refresh batch (and one derived-table
// rebuild) instead of one batch per event.
func drainEvents(
	changed <-chan ops.WatchEvent,
	first ops.WatchEvent,
	limit int,
) []ops.WatchEvent {
	events := make([]ops.WatchEvent, 0, limit)
	events = append(events, first)
	for len(events) < limit {
		select {
		case next := <-changed:
			events = append(events, next)
		default:
			return events
		}
	}
	return events
}

// handleChanges applies one tick's events: a single event keeps the one-page
// path, a batch applies its archive events in ONE refresh batch and its live
// events one by one, falling back to the changed-set refresh when any fails.
func handleChanges(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	events []ops.WatchEvent,
	changed <-chan ops.WatchEvent,
	requestRebuild func(),
	onHead func(string),
) bool {
	if len(events) == 1 {
		return handleChange(ctx, index, store, events[0], changed, requestRebuild, onHead)
	}
	archiveChanges := make([]archiveEventChange, 0, len(events))
	applied := true
	for _, ev := range events {
		if ctx.Err() != nil {
			applied = false
			break
		}
		if ev.Type == "task" {
			dateDir, name, archive, ignored := index.taskEventPath(ev)
			if ignored {
				continue
			}
			if archive {
				archiveChanges = append(archiveChanges, archiveEventChange{
					dateDir: dateDir,
					name:    name,
					deleted: ev.Event == "deleted",
				})
				continue
			}
		}
		if !applyOneEvent(ctx, index, store, ev) {
			applied = false
		}
	}
	if len(archiveChanges) > 0 && !applyArchiveEventChanges(ctx, index, archiveChanges) {
		applied = false
	}
	if applied {
		index.Verify()
		return true
	}
	if !waitQuiet(ctx, changed) {
		return false
	}
	if !refreshChanged(ctx, index, store, onHead) {
		requestRebuild()
	}
	return true
}

// archiveEventChange is one archive page event waiting for the tick's batch.
type archiveEventChange struct {
	dateDir, name string
	deleted       bool
}

// applyArchiveEventChanges applies a tick's archive events in ONE refresh batch,
// so a burst of moves rebuilds the derived archive table once.
func applyArchiveEventChanges(
	ctx context.Context,
	index *Index,
	changes []archiveEventChange,
) bool {
	batch := index.newRefreshBatch()
	ok := true
	for _, change := range changes {
		if ctx.Err() != nil {
			ok = false
			break
		}
		path := archivePath(index.cfg.TasksDir, change.dateDir, change.name)
		if change.deleted {
			batch.removeArchive(path)
			continue
		}
		filePath := filepath.Join(
			index.cfg.VaultPath, filepath.FromSlash(change.dateDir), change.name+".md",
		)
		entry, outcome := index.readArchiveEntry(ctx, change.dateDir, change.name, filePath)
		switch outcome {
		case archiveReadOK:
			batch.upsertArchive(entry)
		case archiveReadNotRegular:
			batch.removeArchive(path)
		default:
			glog.Warningf(
				"watch: reading archived page %q for an incremental update failed, refreshing",
				filePath,
			)
			ok = false
		}
	}
	batch.commit()
	return ok
}

// handleChange applies one filesystem event: the one page it names, and — when
// that page cannot be applied — the changed set since the indexed head. A false
// return means the loop must exit (ctx was cancelled while coalescing).
func handleChange(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	ev ops.WatchEvent,
	changed <-chan ops.WatchEvent,
	requestRebuild func(),
	onHead func(string),
) bool {
	// A task edit or a delete is applied to the one page, not the whole tree:
	// a full rebuild over a 13k-page vault takes ~16s, which would blow the
	// freshness budget. A rename arrives as a delete of the old path followed
	// by a create of the new one, so it is two one-page operations too.
	if applyOneEvent(ctx, index, store, ev) {
		index.Verify()
		return true
	}
	if !waitQuiet(ctx, changed) {
		return false
	}
	if !refreshChanged(ctx, index, store, onHead) {
		requestRebuild()
	}
	return true
}

// handleDropped answers a dropped event. A consumer must not keep applying a
// stream with a hole in it, so a resync is announced before and after the catch
// up. The persisted base already covers everything the missed events would have
// carried, so the catch-up is one diff, not a whole-vault rebuild; only a missing
// base (no build has published yet) still needs one. A false return means the
// loop must exit.
func handleDropped(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	changed <-chan ops.WatchEvent,
	requestRebuildAfterResync func(),
	onHead func(string),
) bool {
	index.PublishResync()
	glog.Warningf("watch: filesystem event dropped; refreshing the changed set")
	// Coalesce first: the burst that overflowed the buffer is still landing, and a
	// read started under it would only abandon its own work.
	if !waitQuiet(ctx, changed) {
		return false
	}
	if refreshChanged(ctx, index, store, onHead) {
		index.PublishResync()
		return true
	}
	requestRebuildAfterResync()
	return true
}

// refreshChanged applies the pages that changed since the commit the index
// content corresponds to, and reports whether the index is now current. False
// means the caller must fall back to a full build: no base has published yet, or
// the diff itself failed. An unreadable page is not a reason to rebuild — the
// refresh leaves that row as it was and the next tick re-diffs it.
func refreshChanged(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	onHead func(string),
) bool {
	// No fingerprint-gated idle check reads the applied fingerprint on this loop,
	// so the refresh skips the page-directory fingerprint walk.
	changed, _, err := index.RefreshChangedNoFingerprint(ctx, store)
	if err != nil {
		if stderrors.Is(err, ErrPartialRefresh) {
			// The base was left where it was, so the next tick re-lists the pages that
			// failed. Escalating to a full build would read the whole vault to recover
			// one page — the cost this path exists to remove — so a partial set is
			// logged and treated as done for this tick.
			glog.Warningf("changed-set refresh applied only part of the set: %v", err)
			return true
		}
		if !stderrors.Is(err, ErrNoIndexedHead) {
			glog.Warningf("changed-set refresh failed: %v", err)
		}
		return false
	}
	if changed > 0 && onHead != nil {
		onHead(ResolveHead(index.cfg.VaultPath))
	}
	return true
}

// rebuildIndex rebuilds the index, advances the change-event baseline and reports
// whether the build actually published its set. A build that abandoned — the page
// set moved, or a write committed mid-read — leaves the previous index serving and
// publishes no delta, so the caller cannot assume the index is now current.
func rebuildIndex(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	onHead func(string),
) bool {
	before := index.Publishes()
	if err := index.Build(ctx, store); err != nil {
		glog.Warningf("watch index rebuild failed: %v", err)
		return false
	}
	if onHead != nil {
		onHead(ResolveHead(index.cfg.VaultPath))
	}
	return index.Publishes() > before
}

// waitQuiet blocks until no change has arrived for watchCoalesce, collapsing a
// save's event burst into one rebuild. It returns false when ctx is cancelled
// first, so the caller can join the watcher and exit.
func waitQuiet(ctx context.Context, changed <-chan ops.WatchEvent) bool {
	quiet := time.NewTimer(watchCoalesce)
	defer quiet.Stop()
	for {
		select {
		case <-changed:
			if !quiet.Stop() {
				select {
				case <-quiet.C:
				default:
				}
			}
			quiet.Reset(watchCoalesce)
		case <-quiet.C:
			return true
		case <-ctx.Done():
			return false
		}
	}
}
