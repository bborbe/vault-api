// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import "github.com/bborbe/vault-api/pkg/stream"

// refreshBatch collects one refresh tick's row mutations so they are committed
// with one fresh slice per row kind instead of one copy per changed page. A
// 30-page tick on a 40k-task vault previously copied the 40k-element slice 30
// times (~1 GiB of garbage); the batch copies it once and publishes the new
// slice only after the whole tick is applied, so a reader holding the old slice
// never sees it change.
type refreshBatch struct {
	i   *Index
	ops []refreshOp
}

type refreshOpKind int

const (
	opUpsertTask refreshOpKind = iota
	opRemoveTask
	opRemoveTaskMovedFrom
	opClearInvalidTask
	opMarkInvalidTask
	opUpsertGoal
	opRemoveGoal
	opClearInvalidGoal
	opMarkInvalidGoal
	opUpsertTopic
	opRemoveTopic
	opClearInvalidTopic
	opMarkInvalidTopic
	opUpsertArchive
	opRemoveArchive
)

type refreshOp struct {
	kind     refreshOpKind
	task     TaskItem
	goal     GoalItem
	topic    TopicItem
	archive  ArchiveEntry
	path     string
	id       string
	name     string
	reason   string
	rejected bool
}

func (i *Index) newRefreshBatch() *refreshBatch {
	return &refreshBatch{i: i}
}

func (b *refreshBatch) upsertTask(item TaskItem) {
	b.ops = append(b.ops, refreshOp{kind: opUpsertTask, task: item})
}

func (b *refreshBatch) removeTask(path string) {
	b.ops = append(b.ops, refreshOp{kind: opRemoveTask, path: path})
}

func (b *refreshBatch) removeTaskMovedFrom(id, path string) {
	b.ops = append(b.ops, refreshOp{kind: opRemoveTaskMovedFrom, id: id, path: path})
}

func (b *refreshBatch) clearInvalidTask(name string) {
	b.ops = append(b.ops, refreshOp{kind: opClearInvalidTask, name: name})
}

func (b *refreshBatch) markInvalidTask(name, reason string) {
	b.ops = append(b.ops, refreshOp{kind: opMarkInvalidTask, name: name, reason: reason})
}

func (b *refreshBatch) upsertGoal(name string, item GoalItem, rejected bool) {
	b.ops = append(
		b.ops,
		refreshOp{kind: opUpsertGoal, name: name, goal: item, rejected: rejected},
	)
}

func (b *refreshBatch) removeGoal(path string) {
	b.ops = append(b.ops, refreshOp{kind: opRemoveGoal, path: path})
}

func (b *refreshBatch) clearInvalidGoal(name string) {
	b.ops = append(b.ops, refreshOp{kind: opClearInvalidGoal, name: name})
}

func (b *refreshBatch) markInvalidGoal(name, reason string) {
	b.ops = append(b.ops, refreshOp{kind: opMarkInvalidGoal, name: name, reason: reason})
}

func (b *refreshBatch) upsertTopic(name string, item TopicItem) {
	b.ops = append(b.ops, refreshOp{kind: opUpsertTopic, name: name, topic: item})
}

func (b *refreshBatch) removeTopic(path string) {
	b.ops = append(b.ops, refreshOp{kind: opRemoveTopic, path: path})
}

func (b *refreshBatch) clearInvalidTopic(name string) {
	b.ops = append(b.ops, refreshOp{kind: opClearInvalidTopic, name: name})
}

func (b *refreshBatch) markInvalidTopic(name, reason string) {
	b.ops = append(b.ops, refreshOp{kind: opMarkInvalidTopic, name: name, reason: reason})
}

func (b *refreshBatch) upsertArchive(entry ArchiveEntry) {
	b.ops = append(b.ops, refreshOp{kind: opUpsertArchive, archive: entry})
}

func (b *refreshBatch) removeArchive(path string) {
	b.ops = append(b.ops, refreshOp{kind: opRemoveArchive, path: path})
}

// commit applies every recorded op under one lock, in the order the pages were
// applied, then publishes the row events after the lock is released.
func (b *refreshBatch) commit() {
	if b == nil || len(b.ops) == 0 {
		return
	}
	c := &batchCommit{i: b.i, extra: len(b.ops)}
	c.i.mu.Lock()
	for _, op := range b.ops {
		c.apply(op)
	}
	counts, tasksChanged := c.finishLocked()
	archiveChanged := c.archiveChanged
	archiveUnreadable := c.i.archiveUnreadable
	archiveNonTerminal := c.i.archiveNonTerminal
	c.i.mu.Unlock()
	if tasksChanged {
		c.i.metrics.SetOpenTasks(counts)
	}
	if tasksChanged || archiveChanged {
		c.i.metrics.SetArchiveUnreadablePages(archiveUnreadable)
		c.i.metrics.SetArchiveNonterminalPages(archiveNonTerminal)
	}
	for _, ev := range c.events {
		c.i.publishChange(ev)
	}
}

// batchCommit is the mutable state of one commit: working copies of the slices
// touched by the tick, the events in page order, and the index being updated.
type batchCommit struct {
	i      *Index
	extra  int
	tasks  []TaskItem
	goals  []GoalItem
	topics []TopicItem

	tasksCopied  bool
	goalsCopied  bool
	topicsCopied bool

	archiveChanged bool

	events []stream.Event

	// changedKeys names the task rows this commit touched, so finishLocked can
	// log their final positions for the list cache's incremental part update.
	changedKeys map[string]struct{}
}

func (c *batchCommit) apply(op refreshOp) {
	switch op.kind {
	case opUpsertTask:
		c.upsertTask(op.task)
	case opRemoveTask:
		c.removeTask(op.path)
	case opRemoveTaskMovedFrom:
		c.removeTaskMovedFrom(op.id, op.path)
	case opClearInvalidTask:
		c.clearInvalidTask(op.name)
	case opMarkInvalidTask:
		c.markInvalidTask(op.name, op.reason)
	case opUpsertGoal:
		c.upsertGoal(op.name, op.goal, op.rejected)
	case opRemoveGoal:
		c.removeGoal(op.path)
	case opClearInvalidGoal:
		c.clearInvalidGoal(op.name)
	case opMarkInvalidGoal:
		c.markInvalidGoal(op.name, op.reason)
	case opUpsertTopic:
		c.upsertTopic(op.name, op.topic)
	case opRemoveTopic:
		c.removeTopic(op.path)
	case opClearInvalidTopic:
		c.clearInvalidTopic(op.name)
	case opMarkInvalidTopic:
		c.markInvalidTopic(op.name, op.reason)
	case opUpsertArchive:
		c.upsertArchive(op.archive)
	case opRemoveArchive:
		c.removeArchive(op.path)
	}
}

func (c *batchCommit) ensureTasks() {
	if c.tasksCopied {
		return
	}
	c.tasks = make([]TaskItem, len(c.i.tasks), len(c.i.tasks)+c.extra)
	copy(c.tasks, c.i.tasks)
	c.tasksCopied = true
}

func (c *batchCommit) ensureGoals() {
	if c.goalsCopied {
		return
	}
	c.goals = make([]GoalItem, len(c.i.goals), len(c.i.goals)+c.extra)
	copy(c.goals, c.i.goals)
	c.goalsCopied = true
}

func (c *batchCommit) ensureTopics() {
	if c.topicsCopied {
		return
	}
	c.topics = make([]TopicItem, len(c.i.topics), len(c.i.topics)+c.extra)
	copy(c.topics, c.i.topics)
	c.topicsCopied = true
}

func (c *batchCommit) upsertTask(item TaskItem) {
	c.ensureTasks()
	at := -1
	for idx := range c.tasks {
		if c.tasks[idx].Path == item.Path {
			at = idx
			break
		}
	}
	if at >= 0 {
		c.tasks[at] = item
	} else {
		c.tasks = append(c.tasks, item)
	}
	warned := false
	for _, key := range []string{item.Title, slugify(item.Title)} {
		if _, present := c.i.invalidTasks[key]; present {
			delete(c.i.invalidTasks, key)
			warned = true
		}
	}
	if warned && c.i.taskWarnings > 0 {
		c.i.taskWarnings--
	}
	c.i.generation++
	c.recordChangedKey(TaskRowKey(item))
	c.events = append(
		c.events,
		stream.Event{Kind: "task", ID: item.ID, Path: item.Path, Item: item},
	)
}

// recordChangedKey names one task row touched by this commit.
func (c *batchCommit) recordChangedKey(key string) {
	if c.changedKeys == nil {
		c.changedKeys = map[string]struct{}{}
	}
	c.changedKeys[key] = struct{}{}
}

func (c *batchCommit) removeTask(path string) {
	c.i.forgetRemovedPathStatLocked(path)
	c.ensureTasks()
	for idx := range c.tasks {
		if c.tasks[idx].Path == path {
			c.removeTaskIndex(idx)
			return
		}
	}
}

func (c *batchCommit) removeTaskMovedFrom(id, path string) {
	c.ensureTasks()
	for idx := range c.tasks {
		if c.tasks[idx].ID == id && c.tasks[idx].Path != path {
			c.i.forgetRemovedPathStatLocked(c.tasks[idx].Path)
			c.removeTaskIndex(idx)
			return
		}
	}
}

func (c *batchCommit) removeTaskIndex(at int) {
	removed := c.tasks[at]
	c.i.forgetRemovedPathStatLocked(removed.Path)
	copy(c.tasks[at:], c.tasks[at+1:])
	c.tasks[len(c.tasks)-1] = TaskItem{}
	c.tasks = c.tasks[:len(c.tasks)-1]
	if clearInvalidEntry(c.i.invalidTasks, removed.Title) && c.i.taskWarnings > 0 {
		c.i.taskWarnings--
	}
	c.i.generation++
	c.recordChangedKey(TaskRowKey(removed))
	c.events = append(
		c.events,
		stream.Event{Kind: "task", ID: removed.ID, Path: removed.Path, Deleted: true},
	)
}

func (c *batchCommit) clearInvalidTask(name string) {
	if clearInvalidEntry(c.i.invalidTasks, name) && c.i.taskWarnings > 0 {
		c.i.taskWarnings--
	}
}

func (c *batchCommit) markInvalidTask(name, reason string) {
	if c.i.invalidTasks == nil {
		c.i.invalidTasks = map[string]string{}
	}
	if markInvalidEntry(c.i.invalidTasks, name, reason) {
		c.i.taskWarnings++
	}
	c.i.generation++
}

func (c *batchCommit) upsertGoal(name string, item GoalItem, rejected bool) {
	c.ensureGoals()
	at := -1
	for idx := range c.goals {
		if c.goals[idx].Path == item.Path {
			at = idx
			break
		}
	}
	replaced := at >= 0
	switch {
	case replaced && !rejected:
		c.goals[at] = item
	case replaced && rejected:
		copy(c.goals[at:], c.goals[at+1:])
		c.goals[len(c.goals)-1] = GoalItem{}
		c.goals = c.goals[:len(c.goals)-1]
	case !replaced && !rejected:
		c.goals = append(c.goals, item)
	}
	if c.i.invalidGoals == nil {
		c.i.invalidGoals = map[string]string{}
	}
	slug := slugify(name)
	_, wasInvalid := c.i.invalidGoals[name]
	if rejected {
		reason := "unknown status " + item.Status
		c.i.invalidGoals[slug] = reason
		c.i.invalidGoals[name] = reason
		if !wasInvalid {
			c.i.goalWarnings++
		}
	} else if wasInvalid {
		delete(c.i.invalidGoals, slug)
		delete(c.i.invalidGoals, name)
		if c.i.goalWarnings > 0 {
			c.i.goalWarnings--
		}
	}
	c.i.generation++
	switch {
	case rejected && replaced:
		c.events = append(
			c.events,
			stream.Event{Kind: "goal", ID: item.ID, Path: item.Path, Deleted: true},
		)
	case !rejected:
		c.events = append(
			c.events,
			stream.Event{Kind: "goal", ID: item.ID, Path: item.Path, Item: item},
		)
	}
}

func (c *batchCommit) removeGoal(path string) {
	c.i.forgetRemovedPathStatLocked(path)
	c.ensureGoals()
	for idx := range c.goals {
		if c.goals[idx].Path != path {
			continue
		}
		removed := c.goals[idx]
		copy(c.goals[idx:], c.goals[idx+1:])
		c.goals[len(c.goals)-1] = GoalItem{}
		c.goals = c.goals[:len(c.goals)-1]
		if clearInvalidEntry(c.i.invalidGoals, removed.Title) && c.i.goalWarnings > 0 {
			c.i.goalWarnings--
		}
		c.i.generation++
		c.events = append(
			c.events,
			stream.Event{Kind: "goal", ID: removed.ID, Path: removed.Path, Deleted: true},
		)
		return
	}
}

func (c *batchCommit) clearInvalidGoal(name string) {
	if clearInvalidEntry(c.i.invalidGoals, name) && c.i.goalWarnings > 0 {
		c.i.goalWarnings--
	}
}

func (c *batchCommit) markInvalidGoal(name, reason string) {
	if c.i.invalidGoals == nil {
		c.i.invalidGoals = map[string]string{}
	}
	if markInvalidEntry(c.i.invalidGoals, name, reason) {
		c.i.goalWarnings++
	}
	c.i.generation++
}

func (c *batchCommit) upsertTopic(name string, item TopicItem) {
	c.ensureTopics()
	at := -1
	for idx := range c.topics {
		if c.topics[idx].Path == item.Path {
			at = idx
			break
		}
	}
	if at >= 0 {
		c.topics[at] = item
	} else {
		c.topics = append(c.topics, item)
	}
	if clearInvalidEntry(c.i.invalidTopics, name) && c.i.topicWarnings > 0 {
		c.i.topicWarnings--
	}
	c.i.generation++
	c.events = append(
		c.events,
		stream.Event{Kind: "topic", ID: item.ID, Path: item.Path, Item: item},
	)
}

func (c *batchCommit) removeTopic(path string) {
	c.i.forgetRemovedPathStatLocked(path)
	c.ensureTopics()
	for idx := range c.topics {
		if c.topics[idx].Path != path {
			continue
		}
		removed := c.topics[idx]
		copy(c.topics[idx:], c.topics[idx+1:])
		c.topics[len(c.topics)-1] = TopicItem{}
		c.topics = c.topics[:len(c.topics)-1]
		c.i.generation++
		c.events = append(
			c.events,
			stream.Event{Kind: "topic", ID: removed.ID, Path: removed.Path, Deleted: true},
		)
		return
	}
}

func (c *batchCommit) clearInvalidTopic(name string) {
	if clearInvalidEntry(c.i.invalidTopics, name) && c.i.topicWarnings > 0 {
		c.i.topicWarnings--
	}
}

func (c *batchCommit) markInvalidTopic(name, reason string) {
	if c.i.invalidTopics == nil {
		c.i.invalidTopics = map[string]string{}
	}
	if markInvalidEntry(c.i.invalidTopics, name, reason) {
		c.i.topicWarnings++
	}
	c.i.generation++
}

func (c *batchCommit) upsertArchive(entry ArchiveEntry) {
	if c.i.archiveByPath == nil {
		c.i.archiveByPath = map[string]ArchiveEntry{}
	}
	// The batch edits the path-keyed source table only; the lookup keys and the
	// derived slices are rebuilt once in finishLocked, so any order of upserts
	// and removes yields the same table a full scan would.
	c.i.archiveByPath[entry.Path] = entry
	// archiveState is owned by the full build scan: an incremental upsert must
	// never turn an unavailable or never-scanned archive ready with a partial
	// table, which would answer 404 instead of the fail-closed 503.
	c.archiveChanged = true
	c.i.generation++
}

func (c *batchCommit) removeArchive(path string) {
	c.i.forgetRemovedPathStatLocked(path)
	if _, exists := c.i.archiveByPath[path]; !exists {
		return
	}
	delete(c.i.archiveByPath, path)
	c.archiveChanged = true
	c.i.generation++
}

// finishLocked publishes the working slices, rebuilds the lookup maps once per
// touched kind, and returns the open-task counts when the task set changed.
func (c *batchCommit) finishLocked() (map[OpenTaskKey]int, bool) {
	if c.tasksCopied {
		c.publishTasksLocked()
	}
	if c.goalsCopied {
		c.i.goals = c.goals
		byID := make(map[string]int, len(c.goals)*3)
		for idx, goal := range c.goals {
			registerGoalKeys(byID, goal, idx)
		}
		c.i.goalByID = byID
	}
	if c.topicsCopied {
		c.i.topics = c.topics
		byID := make(map[string]int, len(c.topics)*3)
		for idx, topic := range c.topics {
			registerTopicKeys(byID, topic, idx)
		}
		c.i.topicByID = byID
	}
	if c.archiveChanged {
		c.i.setArchiveLocked(c.i.archiveByPath)
	}
	if !c.tasksCopied {
		return nil, false
	}
	return openTasksByState(c.tasks), true
}

// publishTasksLocked publishes the working task slice, rebuilds its lookup
// maps, and logs each changed row's final position for the list cache's
// incremental part update. The caller holds i.mu.
func (c *batchCommit) publishTasksLocked() {
	c.i.tasks = c.tasks
	byID := make(map[string]int, len(c.tasks)*3)
	sets := newTaskSets()
	positions := make(map[string]int, len(c.changedKeys))
	for idx, task := range c.tasks {
		registerTask(byID, sets, task, idx)
		key := TaskRowKey(task)
		if _, changed := c.changedKeys[key]; changed {
			positions[key] = idx
		}
	}
	c.i.taskByID = byID
	c.i.taskSets = sets
	changes := make([]TaskRowChange, 0, len(c.changedKeys))
	for key := range c.changedKeys {
		if pos, ok := positions[key]; ok {
			changes = append(changes, TaskRowChange{Key: key, Index: pos})
			continue
		}
		changes = append(changes, TaskRowChange{Key: key, Index: -1, Removed: true})
	}
	c.i.bumpTaskChangesLocked(changes)
}
