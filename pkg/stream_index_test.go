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

type recordingSink struct {
	events []stream.Event
}

func (s *recordingSink) Publish(ev stream.Event) uint64 {
	s.events = append(s.events, ev)
	return uint64(len(s.events))
}

var _ = Describe("Index change stream", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		store     storage.PageStorage
		index     *vaultapi.Index
		sink      *recordingSink
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-stream-test")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "23 Topics"), 0o700)).To(Succeed())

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

	It("publishes an upsert and a removal for one task", func() {
		writeFile(tasksDir, "One", taskFrontmatter("status: in_progress"))
		Expect(index.Build(ctx, store)).To(Succeed())

		page, err := store.ReadPage(ctx, vaultPath, "25 Tasks", "One")
		Expect(err).To(BeNil())
		index.UpsertTask(ctx, page)

		Expect(sink.events).To(HaveLen(1))
		Expect(sink.events[0].Kind).To(Equal("task"))
		Expect(sink.events[0].Vault).To(Equal("test"))
		Expect(sink.events[0].Deleted).To(BeFalse())
		Expect(sink.events[0].ID).ToNot(BeEmpty())

		removed, ok := index.RemoveTask("25 Tasks/One.md")
		Expect(ok).To(BeTrue())
		Expect(removed.Title).To(Equal("One"))

		Expect(sink.events).To(HaveLen(2))
		Expect(sink.events[1].Kind).To(Equal("task"))
		Expect(sink.events[1].Deleted).To(BeTrue())
		Expect(sink.events[1].Path).To(Equal("25 Tasks/One.md"))

		all, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(all).To(BeEmpty())
	})

	It("does not publish when the removal matches nothing", func() {
		Expect(index.Build(ctx, store)).To(Succeed())

		_, ok := index.RemoveTask("25 Tasks/Missing.md")

		Expect(ok).To(BeFalse())
		Expect(sink.events).To(BeEmpty())
	})

	It("publishes an upsert and a removal for a goal and a topic", func() {
		goalsDir := filepath.Join(vaultPath, "24 Goals")
		topicsDir := filepath.Join(vaultPath, "23 Topics")
		writeFile(goalsDir, "Some Goal", taskFrontmatter("page_type: goal", "status: in_progress"))
		writeFile(
			topicsDir,
			"Some Topic",
			taskFrontmatter("page_type: topic", "status: in_progress"),
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		goalPage, err := store.ReadPage(ctx, vaultPath, "24 Goals", "Some Goal")
		Expect(err).To(BeNil())
		index.UpsertGoal(ctx, goalPage)
		Expect(sink.events).To(HaveLen(1))
		Expect(sink.events[0].Kind).To(Equal("goal"))
		Expect(sink.events[0].Deleted).To(BeFalse())

		_, ok := index.RemoveGoal("24 Goals/Some Goal.md")
		Expect(ok).To(BeTrue())
		Expect(sink.events[1].Kind).To(Equal("goal"))
		Expect(sink.events[1].Deleted).To(BeTrue())

		topicPage, err := store.ReadPage(ctx, vaultPath, "23 Topics", "Some Topic")
		Expect(err).To(BeNil())
		index.UpsertTopic(ctx, topicPage)
		Expect(sink.events[2].Kind).To(Equal("topic"))
		Expect(sink.events[2].Deleted).To(BeFalse())

		_, ok = index.RemoveTopic("23 Topics/Some Topic.md")
		Expect(ok).To(BeTrue())
		Expect(sink.events[3].Kind).To(Equal("topic"))
		Expect(sink.events[3].Deleted).To(BeTrue())
	})
})
