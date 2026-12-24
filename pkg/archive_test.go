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

var _ = Describe("Archive index state", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		metrics   *testMetrics
		store     storage.PageStorage
		index     *vaultapi.Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-archive-state")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())

		metrics = &testMetrics{reads: map[string]int64{}}
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		store = storage.NewPageStorage(config)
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

	writeArchived := func(date, name, content string) {
		dir := filepath.Join(tasksDir, "archive", filepath.FromSlash(date))
		Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o600)).To(Succeed())
	}

	It(
		"starts not loaded and becomes ready with an empty archive when the folder is missing",
		func() {
			Expect(index.ArchiveState()).To(Equal(vaultapi.ArchiveNotLoaded))
			Expect(index.Build(ctx, store)).To(Succeed())
			Expect(index.ArchiveState()).To(Equal(vaultapi.ArchiveReady))
			Expect(index.ArchivedEntries()).To(BeEmpty())
			Expect(index.ArchiveUnreadableCount()).To(Equal(0))
			Expect(index.ArchiveNonTerminalCount()).To(Equal(0))
			Expect(metrics.archiveUnreadablePages).To(Equal(0))
			Expect(metrics.archiveNonterminalPages).To(Equal(0))
		},
	)

	It(
		"marks the archive unavailable when the archive path is a regular file, without failing the build",
		func() {
			Expect(os.WriteFile(
				filepath.Join(tasksDir, "archive"),
				[]byte("not a directory"),
				0o600,
			)).To(Succeed())
			Expect(index.Build(ctx, store)).To(Succeed())
			Expect(index.ArchiveState()).To(Equal(vaultapi.ArchiveUnavailable))
			Expect(index.ArchivedEntries()).To(BeEmpty())
			Expect(index.Readiness().Ready).To(BeTrue())
		},
	)

	It("extracts archived pages from a committed export and scans them", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: completed",
			"task_identifier: task-alpha",
		))
		writeArchived("2026/12/01", "Beta",
			"---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBody\n")
		initAndCommit(vaultPath, "seed")

		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.ArchiveState()).To(Equal(vaultapi.ArchiveReady))
		entry, found := index.GetArchivedTask("task-beta")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))

		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Alpha"))
	})

	It("tracks archived entries, counts, lookups and gauges", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: completed",
			"task_identifier: task-alpha",
		))
		writeArchived("2026/12/01", "Beta",
			"---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBody\n")
		writeArchived("2026/12/01", "Delta",
			"---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nBody\n")
		writeArchived("2026/12/01", "Broken",
			"---\nbad: [unclosed\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(index.ArchiveState()).To(Equal(vaultapi.ArchiveReady))
		entries := index.ArchivedEntries()
		Expect(entries).To(HaveLen(3))
		Expect(entries[0].Path).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
		Expect(entries[1].Path).To(Equal("25 Tasks/archive/2026/12/01/Broken.md"))
		Expect(entries[2].Path).To(Equal("25 Tasks/archive/2026/12/01/Delta.md"))
		Expect(index.ArchiveUnreadableCount()).To(Equal(1))
		Expect(index.ArchiveNonTerminalCount()).To(Equal(1))
		Expect(metrics.archiveUnreadablePages).To(Equal(1))
		Expect(metrics.archiveNonterminalPages).To(Equal(1))

		for _, key := range []string{"task-beta", "Beta", "beta"} {
			entry, found := index.GetArchivedTask(key)
			Expect(found).To(BeTrue(), "key=%q", key)
			Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
		}

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(1))
		Expect(items).To(HaveLen(2))
		Expect(items[0].Title).To(Equal("Alpha"))
		Expect(items[1].Title).To(Equal("Delta"))
		Expect(items[1].Path).To(Equal("25 Tasks/archive/2026/12/01/Delta.md"))
		Expect(items[1].Status).To(Equal("in_progress"))

		completed, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{
			Statuses: []string{"completed"},
		})
		Expect(completed).To(HaveLen(1))
		Expect(completed[0].Title).To(Equal("Alpha"))

		inProgress, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{
			Statuses: []string{"in_progress"},
		})
		Expect(inProgress).To(HaveLen(1))
		Expect(inProgress[0].Title).To(Equal("Delta"))

		Expect(index.ExcludedTasks(nil)).To(HaveLen(1))
	})
})

var _ = Describe("Archive page storage reads", func() {
	It("reads an archived page with the archive date directory as pagesDir", func() {
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-archive-storage")
		Expect(err).To(BeNil())
		defer func() { Expect(os.RemoveAll(vaultPath)).To(Succeed()) }()

		archiveDir := filepath.Join(vaultPath, "25 Tasks", "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Beta.md"),
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())

		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		store := storage.NewPageStorage(config)
		page, err := store.ReadPage(
			ctx, vaultPath, "25 Tasks/archive/2026/12/01", "Beta",
		)
		Expect(err).To(BeNil())
		Expect(page.Name).To(Equal("Beta"))
		Expect(string(page.Content)).To(ContainSubstring("task_identifier: task-beta"))

		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		item, _, ok := index.ArchivedTaskItem(ctx, page)
		Expect(ok).To(BeTrue())
		Expect(item.Path).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
		Expect(item.Title).To(Equal("Beta"))
		Expect(item.ID).To(Equal("task-beta"))
		Expect(item.Status).To(Equal("completed"))
	})
})
