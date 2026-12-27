// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"reflect"
)

// maxTaskChangeLog bounds the task-row change log the list cache reads to
// update one part incrementally. A busy vault changes a few rows per tick, so
// this covers hundreds of ticks; a part older than the retained window falls
// back to a full rebuild.
const maxTaskChangeLog = 8192

// TaskRowKey is the identity the list cache keys a task row by: its page path,
// or its id when the row carries no path.
func TaskRowKey(item TaskItem) string {
	if item.Path != "" {
		return item.Path
	}
	return item.ID
}

// TaskRowChange names one task row changed after a part's task generation.
// Index is the row's position in the task slice after the change; it is -1 for
// a removed row. The list cache uses it to place a changed row in the matching
// order without walking every row.
type TaskRowChange struct {
	Key     string
	Index   int
	Removed bool
}

// taskRowChangeEntry is one logged change: the task generation it belongs to
// plus the row change.
type taskRowChangeEntry struct {
	taskGen uint64
	key     string
	index   int
	removed bool
}

// sliceIdentity identifies one published task slice by its backing address and
// length. The index replaces the slice on every task change, so the log's
// recorded identity tells the list cache whether the log still describes the
// rows the index serves.
type sliceIdentity struct {
	ptr uintptr
	len int
}

func taskSliceIdentity(tasks []TaskItem) sliceIdentity {
	if len(tasks) == 0 {
		return sliceIdentity{}
	}
	return sliceIdentity{ptr: reflect.ValueOf(tasks).Pointer(), len: len(tasks)}
}

// TaskPartState is the generation state of one served index at position pos,
// read under one read lock: the task-row generation, the index generation and
// age, and the archive view. A list part built from the same task generation
// can be re-keyed to Generation without reading any rows.
type TaskPartState struct {
	TaskGen        uint64
	Generation     uint64
	AgeSeconds     int64
	ArchiveGen     uint64
	ArchiveState   ArchiveState
	HasArchiveRows bool
}

// TaskPartState returns the generation state of the served index at position
// pos without reading rows. ok is false when pos names no served index or the
// index's task rows no longer match the recorded change log, in which case the
// caller must rebuild the part in full.
func (i *Index) TaskPartState(pos int) (TaskPartState, bool) {
	target, ok := i.servedIndexAt(pos)
	if !ok {
		return TaskPartState{}, false
	}
	target.mu.RLock()
	defer target.mu.RUnlock()
	if target.taskChangesSlice != taskSliceIdentity(target.tasks) {
		return TaskPartState{}, false
	}
	return TaskPartState{
		TaskGen:        target.taskGen,
		Generation:     target.generation,
		AgeSeconds:     ageSeconds(target.verifiedAt),
		ArchiveGen:     target.archiveGeneration,
		ArchiveState:   target.archiveState,
		HasArchiveRows: target.hasArchiveRowsLocked(),
	}, true
}

// TaskPartUpdate is one served index's matching task rows plus the incremental
// change set that connects them to a part built at an earlier task generation.
type TaskPartUpdate struct {
	Tasks        []TaskItem
	Indexes      []int
	Changes      []TaskRowChange
	TaskGen      uint64
	Generation   uint64
	AgeSeconds   int64
	ArchiveGen   uint64
	ArchiveState ArchiveState
	// HasArchiveRows is true when archived rows were appended to Tasks.
	HasArchiveRows bool
	// Covered is true when Changes describes every task-row change between the
	// caller's task generation and TaskGen, so the caller may update its part
	// incrementally; false means rebuild in full.
	Covered bool
	// OK is false when pos names no served index.
	OK bool
}

// TaskPartUpdate returns the matching rows of the served index at position pos
// together with the task-row changes applied after task generation since, all
// read under one read lock so the rows, matching indexes, changes and
// generations describe the same instant. since is the task generation the
// caller's part was built at.
func (i *Index) TaskPartUpdate(
	ctx context.Context,
	filter TaskFilter,
	pos int,
	since uint64,
) TaskPartUpdate {
	target, ok := i.servedIndexAt(pos)
	if !ok {
		return TaskPartUpdate{}
	}
	target.mu.RLock()
	liveTasks := target.tasks
	indexes := target.matchingTaskIndexes(filter)
	entries := target.nonTerminalArchiveEntriesLocked()
	age := ageSeconds(target.verifiedAt)
	gen := target.generation
	archiveReady := target.archiveState == ArchiveReady
	archiveGen := target.archiveGeneration
	archiveState := target.archiveState
	hasArchiveRows := target.hasArchiveRowsLocked()
	changes, taskGen, covered := target.taskChangesLocked(since)
	target.mu.RUnlock()
	update := TaskPartUpdate{
		Tasks:          liveTasks,
		Indexes:        indexes,
		Changes:        changes,
		TaskGen:        taskGen,
		Generation:     gen,
		AgeSeconds:     age,
		ArchiveGen:     archiveGen,
		ArchiveState:   archiveState,
		HasArchiveRows: hasArchiveRows,
		Covered:        covered,
		OK:             true,
	}
	if !archiveReady || len(entries) == 0 {
		return update
	}
	// Archived rows are read per call and appended after the live rows, so the
	// change log cannot map them: the part rebuilds in full.
	update.Covered = false
	archived, failed, complete := target.archiveListItems(ctx, entries, filter)
	if (len(failed) > 0 || !complete) && ctx.Err() != nil {
		update.OK = false
		return update
	}
	if len(archived) == 0 {
		return update
	}
	update.Tasks, update.Indexes = appendArchivedRows(liveTasks, indexes, archived)
	return update
}

// appendArchivedRows appends the archived rows after the live rows, offsetting
// their matching indexes past the live slice.
func appendArchivedRows(
	liveTasks []TaskItem,
	indexes []int,
	archived []TaskItem,
) ([]TaskItem, []int) {
	combined := make([]TaskItem, 0, len(liveTasks)+len(archived))
	combined = append(combined, liveTasks...)
	combined = append(combined, archived...)
	allIndexes := make([]int, 0, len(indexes)+len(archived))
	allIndexes = append(allIndexes, indexes...)
	for idx := range archived {
		allIndexes = append(allIndexes, len(liveTasks)+idx)
	}
	return combined, allIndexes
}

// servedIndexAt resolves the served index at position pos: the primary index
// for 0, then each attached index in order.
func (i *Index) servedIndexAt(pos int) (*Index, bool) {
	if pos < 0 {
		return nil, false
	}
	if pos == 0 {
		return i, true
	}
	extras := i.attachedIndexes()
	if pos > len(extras) {
		return nil, false
	}
	return extras[pos-1], true
}

// hasArchiveRowsLocked reports whether an archived-row list is part of this
// index's task list reads. The caller holds i.mu.
func (i *Index) hasArchiveRowsLocked() bool {
	return i.archiveState == ArchiveReady && i.archiveNonTerminal > 0
}

// taskChangesLocked returns the task rows changed after task generation since,
// the current task generation, and whether the log covers since. The caller
// holds i.mu. ok is false when the caller must rebuild in full: since is older
// than the retained log, or the log does not describe the current task slice.
func (i *Index) taskChangesLocked(since uint64) ([]TaskRowChange, uint64, bool) {
	gen := i.taskGen
	if since > gen {
		return nil, gen, false
	}
	if i.taskChangesSlice != taskSliceIdentity(i.tasks) {
		return nil, gen, false
	}
	if since == gen {
		return nil, gen, true
	}
	if since < i.taskChangesFloor {
		return nil, gen, false
	}
	var changes []TaskRowChange
	for _, entry := range i.taskChanges {
		if entry.taskGen <= since {
			continue
		}
		changes = append(changes, TaskRowChange{
			Key:     entry.key,
			Index:   entry.index,
			Removed: entry.removed,
		})
	}
	return changes, gen, true
}

// bumpTaskChangesLocked records one task commit's row changes: it advances the
// task generation and appends one log entry per changed row. A commit that
// changed rows without naming any advances the floor instead, so a part built
// before it falls back to a full rebuild rather than trusting an empty change
// set. The caller holds i.mu and has already published i.tasks.
func (i *Index) bumpTaskChangesLocked(changes []TaskRowChange) {
	i.taskGen++
	gen := i.taskGen
	logged := 0
	for _, change := range changes {
		if change.Key == "" {
			continue
		}
		i.taskChanges = append(i.taskChanges, taskRowChangeEntry{
			taskGen: gen,
			key:     change.Key,
			index:   change.Index,
			removed: change.Removed,
		})
		logged++
	}
	if logged == 0 {
		i.taskChanges = nil
		i.taskChangesFloor = gen
	} else {
		i.pruneTaskChangesLocked()
	}
	i.taskChangesSlice = taskSliceIdentity(i.tasks)
}

// pruneTaskChangesLocked drops the oldest whole generations once the log
// outgrows its bound, raising the floor to the last dropped generation so a
// part older than it rebuilds in full. The caller holds i.mu.
func (i *Index) pruneTaskChangesLocked() {
	if len(i.taskChanges) <= maxTaskChangeLog {
		return
	}
	cut := len(i.taskChanges) - maxTaskChangeLog
	floor := i.taskChanges[cut-1].taskGen
	keepFrom := cut
	for keepFrom < len(i.taskChanges) && i.taskChanges[keepFrom].taskGen <= floor {
		keepFrom++
	}
	kept := make([]taskRowChangeEntry, len(i.taskChanges)-keepFrom)
	copy(kept, i.taskChanges[keepFrom:])
	i.taskChanges = kept
	if floor > i.taskChangesFloor {
		i.taskChangesFloor = floor
	}
}

// resetTaskChangesLocked records that the whole task slice was replaced (a
// full build, snapshot restore or adopted rebuild): the log is cleared and the
// floor raised to the new task generation so every earlier part rebuilds in
// full. The caller holds i.mu and has already published i.tasks.
func (i *Index) resetTaskChangesLocked() {
	i.taskGen++
	i.taskChanges = nil
	i.taskChangesFloor = i.taskGen
	i.taskChangesSlice = taskSliceIdentity(i.tasks)
}

// TaskChangesSince returns the task rows changed after task generation since
// and the current task generation. ok is false when the retained log no longer
// covers since or does not describe the current task slice.
func (i *Index) TaskChangesSince(since uint64) ([]TaskRowChange, uint64, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.taskChangesLocked(since)
}
