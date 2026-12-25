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
)

var _ = Describe("Incremental refresh of a page that stops parsing", func() {
	var (
		ctx        context.Context
		vaultPath  string
		store      storage.PageStorage
		cfg        vaultapi.Config
		taskPage   = taskFrontmatter("status: next", "phase: execution")
		topicPage  = "---\ntitle: Topic A\n---\n\nBody\n"
		goalPage   = "---\ntitle: Goal A\n---\n\nBody\n"
		brokenPage = "---\ntitle: [broken\n---\n"
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-unparseable")
		Expect(err).To(BeNil())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "23 Topics"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		writeFile(filepath.Join(vaultPath, "25 Tasks"), "Task A", taskPage)
		writeFile(filepath.Join(vaultPath, "23 Topics"), "Topic A", topicPage)
		writeFile(filepath.Join(vaultPath, "24 Goals"), "Goal A", goalPage)
		initGitRepo(vaultPath)
		commitAll(vaultPath, "seed")

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store = storage.NewPageStorage(storageConfig)
		cfg = vaultapi.Config{
			VaultPath:  vaultPath,
			VaultName:  "topics",
			TasksDir:   "25 Tasks",
			GoalsDir:   "24 Goals",
			TopicsDir:  "23 Topics",
			StaleAfter: 0,
		}
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("drops a topic's stale row instead of retrying it every tick", func() {
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		topics, _, _ := index.QueryTopics()
		Expect(topics).To(HaveLen(1))

		// Break the frontmatter in the working tree: the next refresh must drop the
		// row, not keep serving the pre-break one and re-fail forever.
		topicPath := filepath.Join(vaultPath, "23 Topics", "Topic A.md")
		Expect(os.WriteFile(topicPath, []byte(brokenPage), 0o600)).To(Succeed())

		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).To(BeNil(), "a broken page is not a partial refresh")
		topics, warnings, _ := index.QueryTopics()
		Expect(topics).To(BeEmpty())
		Expect(warnings).To(Equal(1))

		// Idempotent: a second tick counts nothing new.
		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).To(BeNil())
		_, warnings, _ = index.QueryTopics()
		Expect(warnings).To(Equal(1))

		// Repaired: the row comes back and the warning goes with it, which a bare
		// counter could never do.
		Expect(os.WriteFile(topicPath, []byte(topicPage), 0o600)).To(Succeed())
		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).To(BeNil())
		topics, warnings, _ = index.QueryTopics()
		Expect(topics).To(HaveLen(1))
		Expect(warnings).To(Equal(0))
	})

	It("serves a task whose frontmatter breaks degraded, as a full build does", func() {
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())

		// The YAML is broken but the status line is still legible, which is the case a
		// full build serves degraded — the refresh must not keep the old row nor drop it.
		taskPath := filepath.Join(vaultPath, "25 Tasks", "Task A.md")
		Expect(os.WriteFile(
			taskPath,
			[]byte("---\nstatus: next\nphase: [broken\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())

		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).To(BeNil())
		tasks, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(tasks).To(HaveLen(1))
		Expect(tasks[0].Status).To(Equal("next"))
		Expect(warnings).To(Equal(0))

		// A page with no legible status is dropped and counted once.
		Expect(os.WriteFile(taskPath, []byte(brokenPage), 0o600)).To(Succeed())
		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).To(BeNil())
		tasks, warnings, _ = index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(tasks).To(BeEmpty())
		Expect(warnings).To(Equal(1))
	})

	It("drops a goal row whose frontmatter stops parsing, and clears it on repair", func() {
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		goals, warnings, _ := index.QueryGoals()
		Expect(goals).To(HaveLen(1))
		Expect(warnings).To(Equal(0))

		goalPath := filepath.Join(vaultPath, "24 Goals", "Goal A.md")
		Expect(os.WriteFile(goalPath, []byte(brokenPage), 0o600)).To(Succeed())
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).To(BeNil())
		goals, warnings, _ = index.QueryGoals()
		Expect(goals).To(BeEmpty())
		Expect(warnings).To(Equal(1))

		Expect(os.WriteFile(goalPath, []byte(goalPage), 0o600)).To(Succeed())
		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).To(BeNil())
		goals, warnings, _ = index.QueryGoals()
		Expect(goals).To(HaveLen(1))
		Expect(warnings).To(Equal(0))
	})
})
