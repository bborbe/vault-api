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

var _ = Describe("exported task pages", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		goalsDir  string
		metrics   *testMetrics
		store     storage.PageStorage
		index     *vaultapi.Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-task-pages-test")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		goalsDir = filepath.Join(vaultPath, "24 Goals")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())

		metrics = &testMetrics{reads: map[string]int64{}}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = vaultapi.NewCountingPageStorage(
			storage.NewPageStorage(storageConfig),
			metrics,
		)
		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, metrics)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("serves exported task pages without reading them through the page storage", func() {
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Alpha.md"),
			[]byte(
				"---\nstatus: in_progress\nphase: execution\ntask_identifier: 11111111-1111-1111-1111-111111111111\n---\n\n## Open Questions\n\n- What now?\n\n## Progress\n\n- [x] done\n- [ ] open\n",
			),
			0o600,
		)).To(Succeed())
		initAndCommit(vaultPath, "seed")

		Expect(index.Build(ctx, store)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(0))
		Expect(items).To(HaveLen(1))
		Expect(items[0].ID).To(Equal("11111111-1111-1111-1111-111111111111"))
		Expect(items[0].Path).To(Equal("25 Tasks/Alpha.md"))
		Expect(items[0].OpenQuestions).To(HaveLen(1))
		Expect(items[0].OpenQuestions[0].Text).To(Equal("What now?"))
		Expect(items[0].ProgressHash).NotTo(BeEmpty())
		Expect(items[0].UpdatedAt).NotTo(BeNil())
		// The task pages come from the export stream, never through the page
		// storage: a build of one task reads nothing.
		Expect(metrics.reads[vaultapi.FileReadKindRead]).To(Equal(int64(0)))
	})

	It(
		"serves a page with unparseable frontmatter degraded when its status line is readable",
		func() {
			Expect(os.WriteFile(
				filepath.Join(tasksDir, "Broken.md"),
				[]byte("---\nstatus: next\nbad: [unclosed\n---\n\nBody\n"),
				0o600,
			)).To(Succeed())
			initAndCommit(vaultPath, "seed")

			Expect(index.Build(ctx, store)).To(Succeed())

			items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
			Expect(warnings).To(Equal(0))
			Expect(items).To(HaveLen(1))
			Expect(items[0].Degraded).To(BeTrue())
			Expect(items[0].Status).To(Equal("next"))
		},
	)

	It("excludes a page with unparseable frontmatter and no readable status as a warning", func() {
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Broken.md"),
			[]byte("---\nbad: [unclosed\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())
		initAndCommit(vaultPath, "seed")

		Expect(index.Build(ctx, store)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(1))
		Expect(items).To(BeEmpty())
	})

	It("ignores files nested under the tasks directory", func() {
		Expect(os.MkdirAll(filepath.Join(tasksDir, "sub"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "sub", "Nested.md"),
			[]byte(
				"---\nstatus: next\ntask_identifier: 22222222-2222-2222-2222-222222222222\n---\n\nBody\n",
			),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Alpha.md"),
			[]byte(
				"---\nstatus: next\ntask_identifier: 11111111-1111-1111-1111-111111111111\n---\n\nBody\n",
			),
			0o600,
		)).To(Succeed())
		initAndCommit(vaultPath, "seed")

		Expect(index.Build(ctx, store)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(0))
		Expect(items).To(HaveLen(1))
		Expect(items[0].ID).To(Equal("11111111-1111-1111-1111-111111111111"))
	})
})
