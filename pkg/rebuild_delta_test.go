// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"os"
	"path/filepath"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/stream"
)

// A full rebuild is the only path that delivers a write made outside vault-api
// when the filesystem watcher is degraded, so it must announce the rows it
// changed. Before this, publishIfUnmoved swapped the row set and published
// nothing, and the board kept serving the pre-rebuild goal and topic cards.
var _ = Describe("Index rebuild change stream", func() {
	var (
		ctx       context.Context
		vaultPath string
		store     storage.PageStorage
		index     *vaultapi.Index
		sink      *recordingSink
	)

	goalsDir := func() string { return filepath.Join(vaultPath, "24 Goals") }
	topicsDir := func() string { return filepath.Join(vaultPath, "23 Topics") }
	tasksDir := func() string { return filepath.Join(vaultPath, "25 Tasks") }

	writePage := func(dir, name, body string) {
		Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, name+".md"), []byte(body), 0o600)).To(Succeed())
	}

	eventsOfKind := func(kind string) []stream.Event {
		matched := make([]stream.Event, 0)
		for _, ev := range sink.events {
			if ev.Kind == kind {
				matched = append(matched, ev)
			}
		}
		return matched
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-rebuild-delta-test")
		Expect(err).To(BeNil())
		for _, dir := range []string{"25 Tasks", "24 Goals", "23 Topics"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o700)).To(Succeed())
		}

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store = storage.NewPageStorage(storageConfig)
		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, vaultapi.NewNoopMetrics())
		sink = &recordingSink{}
		index.SetChangeSink(sink)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	// A task row reaches the board through this stream alone: the watcher applies a
	// task edit incrementally when it can, so a task write delivered only by a
	// rebuild is exactly the change a degraded watcher lost. Leaving tasks out of
	// the delta left the board serving the pre-rebuild card with no event coming.
	It("publishes a task event when a rebuild sees a changed task page", func() {
		writePage(tasksDir(), "A Task", taskFrontmatter("status: in_progress"))
		Expect(index.Build(ctx, store)).To(Succeed())
		sink.events = nil

		writePage(tasksDir(), "A Task", taskFrontmatter(
			"status: in_progress",
			"flag: true",
			"flag_set_by: operator",
		))
		Expect(index.Build(ctx, store)).To(Succeed())

		tasks := eventsOfKind("task")
		Expect(tasks).To(HaveLen(1))
		Expect(tasks[0].ID).NotTo(BeEmpty())
		Expect(tasks[0].Deleted).To(BeFalse())
		Expect(tasks[0].Path).To(Equal("25 Tasks/A Task.md"))
	})

	It("publishes a task delete when a rebuild no longer sees the page", func() {
		writePage(tasksDir(), "Gone Task", taskFrontmatter("status: in_progress"))
		Expect(index.Build(ctx, store)).To(Succeed())
		tasks, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
		Expect(tasks).To(HaveLen(1))
		goneID := tasks[0].ID
		sink.events = nil

		Expect(os.Remove(filepath.Join(tasksDir(), "Gone Task.md"))).To(Succeed())
		Expect(index.Build(ctx, store)).To(Succeed())

		deleted := eventsOfKind("task")
		Expect(deleted).To(HaveLen(1))
		Expect(deleted[0].Deleted).To(BeTrue())
		Expect(deleted[0].ID).To(Equal(goneID))
	})

	It("publishes nothing when a rebuild changes no task row", func() {
		writePage(tasksDir(), "Unchanged Task", taskFrontmatter("status: in_progress"))
		Expect(index.Build(ctx, store)).To(Succeed())
		sink.events = nil

		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(eventsOfKind("task")).To(BeEmpty())
	})

	It("publishes a goal event when a rebuild sees a changed goal page", func() {
		writePage(goalsDir(), "A Goal",
			"---\npage_type: goal\nstatus: in_progress\nflag: false\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())
		sink.events = nil

		// The write a rebuild must deliver: a page changed on disk, no API call.
		writePage(
			goalsDir(),
			"A Goal",
			"---\npage_type: goal\nstatus: in_progress\nflag: true\nflag_set_by: operator\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		goals := eventsOfKind("goal")
		Expect(goals).To(HaveLen(1))
		Expect(goals[0].ID).To(Equal("a-goal"))
		Expect(goals[0].Deleted).To(BeFalse())
		Expect(goals[0].Path).To(Equal("24 Goals/A Goal.md"))
	})

	It("publishes a topic event when a rebuild sees a changed topic page", func() {
		writePage(topicsDir(), "A Topic",
			"---\npage_type: topic\nstatus: in_progress\nflag: false\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())
		sink.events = nil

		writePage(
			topicsDir(),
			"A Topic",
			"---\npage_type: topic\nstatus: in_progress\nflag: true\nflag_set_by: operator\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		topics := eventsOfKind("topic")
		Expect(topics).To(HaveLen(1))
		Expect(topics[0].ID).To(Equal("a-topic"))
		Expect(topics[0].Deleted).To(BeFalse())
	})

	It("publishes a delete when a rebuild no longer sees the page", func() {
		writePage(goalsDir(), "Gone Goal",
			"---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())
		sink.events = nil

		Expect(os.Remove(filepath.Join(goalsDir(), "Gone Goal.md"))).To(Succeed())
		Expect(index.Build(ctx, store)).To(Succeed())

		goals := eventsOfKind("goal")
		Expect(goals).To(HaveLen(1))
		Expect(goals[0].Deleted).To(BeTrue())
		Expect(goals[0].ID).To(Equal("gone-goal"))
	})

	It("publishes nothing when a rebuild changes no goal or topic row", func() {
		writePage(goalsDir(), "Unchanged Goal",
			"---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())
		sink.events = nil

		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(eventsOfKind("goal")).To(BeEmpty())
		Expect(eventsOfKind("topic")).To(BeEmpty())
	})

	It("publishes a topic delete when a rebuild no longer sees the page", func() {
		writePage(topicsDir(), "Gone Topic",
			"---\npage_type: topic\nstatus: in_progress\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())
		sink.events = nil

		Expect(os.Remove(filepath.Join(topicsDir(), "Gone Topic.md"))).To(Succeed())
		Expect(index.Build(ctx, store)).To(Succeed())

		topics := eventsOfKind("topic")
		Expect(topics).To(HaveLen(1))
		Expect(topics[0].Deleted).To(BeTrue())
		Expect(topics[0].ID).To(Equal("gone-topic"))
	})

	// A failed build clears the index's "built" flag but leaves the last good
	// rows in place, so the delta must key off "a set was published before",
	// not "the last build succeeded". Keying off the latter drops the change in
	// exactly the degraded-watcher scenario this fix exists for.
	It("publishes the delta across a failed build in between", func() {
		writePage(goalsDir(), "A Goal",
			"---\npage_type: goal\nstatus: in_progress\nflag: false\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())
		sink.events = nil

		// An unreadable goal directory fails the build's pre-read capture, which
		// marks the index unbuilt while the previously published rows stay put.
		Expect(os.Chmod(goalsDir(), 0o000)).To(Succeed())
		Expect(index.Build(ctx, store)).ToNot(Succeed())
		Expect(os.Chmod(goalsDir(), 0o700)).To(Succeed())

		writePage(
			goalsDir(),
			"A Goal",
			"---\npage_type: goal\nstatus: in_progress\nflag: true\nflag_set_by: operator\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		goals := eventsOfKind("goal")
		Expect(goals).To(HaveLen(1))
		Expect(goals[0].ID).To(Equal("a-goal"))
		Expect(goals[0].Deleted).To(BeFalse())
	})
})
