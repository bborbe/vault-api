// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"reflect"

	"github.com/bborbe/vault-api/pkg/stream"
)

// rebuildDeltaEvents returns the row-change events a full rebuild must publish.
//
// The incremental paths already announce their own writes — UpsertGoal,
// UpsertTopic, UpsertTask and their removals each call publishChange — but a
// rebuild swaps the whole row set at once and announced nothing, so any write
// delivered by a rebuild (a git-HEAD change, or the periodic resync when the
// filesystem watcher is degraded) reached the index and never the stream. The
// board consumes the stream, so a goal or topic card stayed stale until vault-ui
// refreshed by another route.
//
// Task rows are deliberately out of scope: they carry per-row state the board
// refreshes on its own task poll, and widening this delta to them is a separate
// change. A task write delivered only by a rebuild is therefore still
// unpublished — filed separately rather than fixed here, so this diff stays the
// goal-and-topic fix its task describes.
//
// Only rows that differ are returned, compared by reflect.DeepEqual because the
// row types carry slices and are not comparable. An unchanged rebuild therefore
// publishes nothing, which is what keeps the resync ticker quiet.
func rebuildDeltaEvents(
	oldGoals, newGoals []GoalItem,
	oldTopics, newTopics []TopicItem,
) []stream.Event {
	events := make([]stream.Event, 0)

	oldGoalByID := make(map[string]GoalItem, len(oldGoals))
	for _, goal := range oldGoals {
		oldGoalByID[goal.ID] = goal
	}
	for _, goal := range newGoals {
		if previous, ok := oldGoalByID[goal.ID]; ok && reflect.DeepEqual(previous, goal) {
			delete(oldGoalByID, goal.ID)
			continue
		}
		delete(oldGoalByID, goal.ID)
		events = append(
			events,
			stream.Event{Kind: "goal", ID: goal.ID, Path: goal.Path, Item: goal},
		)
	}
	for _, goal := range oldGoals {
		if removed, ok := oldGoalByID[goal.ID]; ok {
			events = append(
				events,
				stream.Event{Kind: "goal", ID: removed.ID, Path: removed.Path, Deleted: true},
			)
		}
	}

	oldTopicByID := make(map[string]TopicItem, len(oldTopics))
	for _, topic := range oldTopics {
		oldTopicByID[topic.ID] = topic
	}
	for _, topic := range newTopics {
		if previous, ok := oldTopicByID[topic.ID]; ok && reflect.DeepEqual(previous, topic) {
			delete(oldTopicByID, topic.ID)
			continue
		}
		delete(oldTopicByID, topic.ID)
		events = append(
			events,
			stream.Event{Kind: "topic", ID: topic.ID, Path: topic.Path, Item: topic},
		)
	}
	for _, topic := range oldTopics {
		if removed, ok := oldTopicByID[topic.ID]; ok {
			events = append(
				events,
				stream.Event{Kind: "topic", ID: removed.ID, Path: removed.Path, Deleted: true},
			)
		}
	}

	return events
}
