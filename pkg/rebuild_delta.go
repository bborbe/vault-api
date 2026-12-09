// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"reflect"

	"github.com/bborbe/vault-api/pkg/stream"
)

// maxRebuildDeltaEvents bounds how many row events one rebuild may publish. Past
// it the caller announces a single resync instead: a checkout or a merge moves
// every page's mtime — which is a row's UpdatedAt — so a full rebuild over a large
// vault would otherwise announce every row at once.
const maxRebuildDeltaEvents = 100

// rebuildDeltaEvents returns the row-change events a full rebuild must publish.
//
// The incremental paths already announce their own writes — UpsertGoal,
// UpsertTopic, UpsertTask and their removals each call publishChange — but a
// rebuild swaps the whole row set at once and announced nothing, so any write
// delivered by a rebuild (a git-HEAD change, or the periodic resync when the
// filesystem watcher is degraded) reached the index and never the stream. The
// board consumes the stream, so a row card stayed stale until vault-ui refreshed
// by another route.
//
// Task rows are included. A task write that only a rebuild delivers is a change
// the watcher never applied incrementally — the resync path, or a change the
// watcher dropped — and a task row reaches the board through this stream alone,
// so leaving it out left the board serving the pre-rebuild card with no event
// coming at all.
//
// Only rows that differ are returned, compared by reflect.DeepEqual because the
// row types carry slices and are not comparable. An unchanged rebuild therefore
// publishes nothing, which is what keeps the resync ticker quiet.
func rebuildDeltaEvents(
	oldTasks, newTasks []TaskItem,
	oldGoals, newGoals []GoalItem,
	oldTopics, newTopics []TopicItem,
) []stream.Event {
	events := make(
		[]stream.Event,
		0,
		len(oldTasks)+len(oldGoals)+len(oldTopics),
	)
	events = append(events, taskDeltaEvents(oldTasks, newTasks)...)
	events = append(events, goalDeltaEvents(oldGoals, newGoals)...)
	events = append(events, topicDeltaEvents(oldTopics, newTopics)...)
	return events
}

// taskDeltaEvents returns the task rows a rebuild changed. Deletes come before
// upserts: a task whose identifier moved is a delete of the old row plus a create
// of the new one, and a consumer keyed by identifier drops the row when it applies
// the delete, so an upsert applied first would be erased by the delete after it.
func taskDeltaEvents(oldTasks, newTasks []TaskItem) []stream.Event {
	return rowDeltaEvents(
		oldTasks,
		newTasks,
		"task",
		func(task TaskItem) string { return task.ID },
		func(task TaskItem) string { return task.Path },
	)
}

// goalDeltaEvents returns the goal rows a rebuild changed.
func goalDeltaEvents(oldGoals, newGoals []GoalItem) []stream.Event {
	return rowDeltaEvents(
		oldGoals,
		newGoals,
		"goal",
		func(goal GoalItem) string { return goal.ID },
		func(goal GoalItem) string { return goal.Path },
	)
}

// topicDeltaEvents returns the topic rows a rebuild changed.
func topicDeltaEvents(oldTopics, newTopics []TopicItem) []stream.Event {
	return rowDeltaEvents(
		oldTopics,
		newTopics,
		"topic",
		func(topic TopicItem) string { return topic.ID },
		func(topic TopicItem) string { return topic.Path },
	)
}

// rowDeltaEvents diffs one row type's previous and current set. Deletes come
// before upserts: a row whose identifier moved is a delete of the old row plus a
// create of the new one, and a consumer keyed by identifier drops the row when it
// applies the delete, so an upsert applied first would be erased by the delete
// after it.
func rowDeltaEvents[T any](
	oldRows, newRows []T,
	kind string,
	idOf func(T) string,
	pathOf func(T) string,
) []stream.Event {
	events := make([]stream.Event, 0, len(oldRows))
	previousByID := make(map[string]T, len(oldRows))
	for _, row := range oldRows {
		previousByID[idOf(row)] = row
	}
	upserts := make([]stream.Event, 0, len(newRows))
	for _, row := range newRows {
		previous, ok := previousByID[idOf(row)]
		delete(previousByID, idOf(row))
		if ok && reflect.DeepEqual(previous, row) {
			continue
		}
		upserts = append(
			upserts,
			stream.Event{Kind: kind, ID: idOf(row), Path: pathOf(row), Item: row},
		)
	}
	for _, row := range oldRows {
		if removed, ok := previousByID[idOf(row)]; ok {
			events = append(
				events,
				stream.Event{
					Kind:    kind,
					ID:      idOf(removed),
					Path:    pathOf(removed),
					Deleted: true,
				},
			)
		}
	}
	return append(events, upserts...)
}
