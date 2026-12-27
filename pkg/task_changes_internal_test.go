// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("task change log guard", func() {
	It("refuses to claim coverage when the task slice changed without a log entry", func() {
		index := NewIndex(Config{VaultName: "test"}, NewNoopMetrics())
		index.mu.Lock()
		index.tasks = []TaskItem{{Path: "25 Tasks/A.md", ID: "a", Title: "A"}}
		index.generation++
		index.resetTaskChangesLocked()
		index.mu.Unlock()

		state, ok := index.TaskPartState(0)
		Expect(ok).To(BeTrue())
		start := state.TaskGen

		// A mutation path that replaced the slice without logging a change must
		// not look like "no task row changed".
		index.mu.Lock()
		index.tasks = []TaskItem{{Path: "25 Tasks/A.md", ID: "a", Title: "A changed"}}
		index.generation++
		index.mu.Unlock()

		_, ok = index.TaskPartState(0)
		Expect(ok).To(BeFalse())
		_, _, covered := index.TaskChangesSince(start)
		Expect(covered).To(BeFalse())
		update := index.TaskPartUpdate(context.Background(), TaskFilter{}, 0, start)
		Expect(update.OK).To(BeTrue())
		Expect(update.Covered).To(BeFalse())
	})

	It("prunes the oldest generations and raises the floor", func() {
		index := NewIndex(Config{VaultName: "test"}, NewNoopMetrics())
		index.mu.Lock()
		index.tasks = []TaskItem{}
		index.resetTaskChangesLocked()
		for i := 0; i < maxTaskChangeLog+10; i++ {
			index.tasks = append(index.tasks, TaskItem{Path: "row-" + string(rune('a'+i%26))})
			index.bumpTaskChangesLocked([]TaskRowChange{{Key: "row", Index: i}})
		}
		gen := index.taskGen
		floor := index.taskChangesFloor
		index.mu.Unlock()
		Expect(len(index.taskChanges)).To(BeNumerically("<=", maxTaskChangeLog))
		Expect(floor).To(BeNumerically(">", 0))

		// A part older than the floor falls back to a full rebuild.
		_, _, covered := index.TaskChangesSince(floor - 1)
		Expect(covered).To(BeFalse())
		// A part at or after the floor is covered by the retained log.
		_, _, covered = index.TaskChangesSince(gen)
		Expect(covered).To(BeTrue())
	})
})
