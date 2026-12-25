// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"os"
	"path/filepath"
	"time"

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
	It("keeps both archived pages when two share a title without an identifier", func() {
		writeArchived("2026/12/01", "Dup", taskFrontmatter("status: in_progress"))
		writeArchived("2026/12/02", "Dup", taskFrontmatter("status: in_progress"))
		Expect(index.Build(ctx, store)).To(Succeed())

		entries := index.ArchivedEntries()
		Expect(entries).To(HaveLen(2))
		Expect(entries[0].Path).To(Equal("25 Tasks/archive/2026/12/01/Dup.md"))
		Expect(entries[1].Path).To(Equal("25 Tasks/archive/2026/12/02/Dup.md"))
		Expect(index.ArchiveNonTerminalCount()).To(Equal(2))

		// The later path wins the shared title key, deterministically.
		entry, found := index.GetArchivedTask("Dup")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/02/Dup.md"))

		items, _, _ := index.QueryTasks(ctx, vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(2))
		paths := []string{items[0].Path, items[1].Path}
		Expect(paths).To(ConsistOf(
			"25 Tasks/archive/2026/12/01/Dup.md",
			"25 Tasks/archive/2026/12/02/Dup.md",
		))
	})

	It("keeps both unreadable pages sharing a title and counts them consistently", func() {
		writeArchived("2026/12/01", "Broken", "---\nbad: [unclosed\n---\nBody\n")
		writeArchived("2026/12/02", "Broken", "---\nbad: [unclosed\n---\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(index.ArchivedEntries()).To(HaveLen(2))
		Expect(index.ArchiveUnreadableCount()).To(Equal(2))
		Expect(index.ArchiveNonTerminalCount()).To(Equal(0))
	})

	It("searches unreadable frontmatter only, in path order, and exact keys separately", func() {
		writeArchived(
			"2026/12/01",
			"Alpha",
			"---\ntask_identifier: id-dup\nbad: [unclosed\n---\nBody\n",
		)
		writeArchived(
			"2026/12/02",
			"Zulu",
			"---\ntask_identifier: id-dup\nbad: [unclosed\n---\nBody\n",
		)
		writeArchived(
			"2026/12/01",
			"BodyOnly",
			"---\nbad: [unclosed\n---\nbody-identifier-only\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		// Deterministic: the sorted-first path wins every call.
		for i := 0; i < 5; i++ {
			entry, found := index.GetArchivedTask("id-dup")
			Expect(found).To(BeTrue())
			Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Alpha.md"))
		}
		// Body text never matches, and a miss is a miss.
		_, found := index.GetArchivedTask("body-identifier-only")
		Expect(found).To(BeFalse())
		_, found = index.GetArchivedTask("no-such-identifier")
		Expect(found).To(BeFalse())
		// The exact-key lookup never searches content at all.
		_, found = index.GetArchivedTaskByKey("id-dup")
		Expect(found).To(BeFalse())
	})

	It(
		"reads an archived row from the commit its entry was scanned from, not the dirty working tree",
		func() {
			initGitRepo(vaultPath)
			writeArchived(
				"2026/12/01",
				"Beta",
				taskFrontmatter(
					"task_identifier: task-beta",
					"status: in_progress",
					"assignee: head-assignee",
				),
			)
			commitAll(vaultPath, "commit beta")
			// Dirty working tree: uncommitted content for the same archived page.
			writeArchived(
				"2026/12/01",
				"Beta",
				taskFrontmatter(
					"task_identifier: task-beta",
					"status: in_progress",
					"assignee: dirty-assignee",
				),
			)
			Expect(index.Build(ctx, store)).To(Succeed())

			entries := index.ArchivedEntries()
			Expect(entries).To(HaveLen(1))
			Expect(entries[0].SourceHead).NotTo(BeEmpty())
			items, _, _ := index.QueryTasks(ctx, vaultapi.TaskFilter{})
			Expect(items).To(HaveLen(1))
			Expect(items[0].Path).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
			Expect(items[0].Assignee).To(Equal("head-assignee"))

			// Even with the page removed from the working tree, the row still comes
			// from the commit the entry was scanned from.
			Expect(os.Remove(
				filepath.Join(tasksDir, "archive", "2026", "12", "01", "Beta.md"),
			)).To(Succeed())
			items, _, _ = index.QueryTasks(ctx, vaultapi.TaskFilter{})
			Expect(items).To(HaveLen(1))
			Expect(items[0].Assignee).To(Equal("head-assignee"))
		},
	)

	It(
		"serves readable rows with the gap named and keeps the real generation when an archived row cannot be read",
		func() {
			writeArchived(
				"2026/12/01",
				"Delta",
				taskFrontmatter("task_identifier: task-delta", "status: in_progress"),
			)
			Expect(index.Build(ctx, store)).To(Succeed())

			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, _, _, _, ok := index.TaskPartRows(cancelled, vaultapi.TaskFilter{}, 0)
			Expect(ok).To(BeFalse())

			Expect(os.Remove(
				filepath.Join(tasksDir, "archive", "2026", "12", "01", "Delta.md"),
			)).To(Succeed())
			_, _, _, _, ok = index.TaskPartRows(ctx, vaultapi.TaskFilter{}, 0)
			Expect(ok).To(BeTrue())
			_, _, gen, ok := index.QueryTaskPart(ctx, vaultapi.TaskFilter{}, 0)
			Expect(ok).To(BeTrue())
			Expect(gen).NotTo(Equal(uint64(0)))
			_, excluded, _ := index.QueryTasksForList(ctx, vaultapi.TaskFilter{}, nil)
			Expect(excluded).To(ContainElement(vaultapi.ExcludedPage{
				Vault:  "test",
				Name:   "25 Tasks/archive/2026/12/01/Delta.md",
				Reason: "archived page could not be read",
			}))
		},
	)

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

var _ = Describe("Attached task lookup with archives", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	newVault := func(prefix string) (string, vaultapi.Config, storage.PageStorage) {
		root, err := os.MkdirTemp("", prefix)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(root) })
		Expect(os.MkdirAll(filepath.Join(root, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		return root, vaultapi.Config{
			VaultPath: root,
			VaultName: filepath.Base(prefix),
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, storage.NewPageStorage(config)
	}

	writeVaultFile := func(root, rel, content string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		Expect(os.MkdirAll(filepath.Dir(full), 0o700)).To(Succeed())
		Expect(os.WriteFile(full, []byte(content), 0o600)).To(Succeed())
	}

	It("resolves an archived attached page by identifier, title and slug", func() {
		_, cfg, store := newVault("vault-api-attached-archive")
		writeVaultFile(
			cfg.VaultPath,
			"25 Tasks/archive/2026/12/01/Beta.md",
			"---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n",
		)
		attached := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(attached.Build(ctx, store)).To(Succeed())
		primary := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: cfg.VaultPath + "-primary",
			VaultName: "primary",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		primary.Attach(attached)

		for _, key := range []string{"task-beta", "Beta", "beta"} {
			item, gotCfg, invalid, found := primary.GetAttachedTaskInVault(ctx, cfg.VaultName, key)
			Expect(found).To(BeTrue(), key)
			Expect(invalid).To(BeEmpty(), key)
			Expect(gotCfg.VaultName).To(Equal(cfg.VaultName))
			Expect(item.Path).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
			Expect(item.Status).To(Equal("completed"))
		}
		item, gotCfg, invalid, found := primary.GetAttachedTask(ctx, "task-beta")
		Expect(found).To(BeTrue())
		Expect(invalid).To(BeEmpty())
		Expect(gotCfg.VaultName).To(Equal(cfg.VaultName))
		Expect(item.Path).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
	})

	It("prefers a live attached row over an archived one in another vault", func() {
		_, archivedCfg, archivedStore := newVault("vault-api-attached-a")
		writeVaultFile(
			archivedCfg.VaultPath,
			"25 Tasks/archive/2026/12/01/Shared.md",
			"---\ntask_identifier: task-shared\nstatus: completed\n---\n\nArchived\n",
		)
		_, liveCfg, liveStore := newVault("vault-api-attached-b")
		writeVaultFile(
			liveCfg.VaultPath,
			"25 Tasks/Shared.md",
			"---\ntask_identifier: task-shared\nstatus: in_progress\n---\n\nLive\n",
		)
		archived := vaultapi.NewIndex(archivedCfg, vaultapi.NewNoopMetrics())
		Expect(archived.Build(ctx, archivedStore)).To(Succeed())
		live := vaultapi.NewIndex(liveCfg, vaultapi.NewNoopMetrics())
		Expect(live.Build(ctx, liveStore)).To(Succeed())
		primary := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: liveCfg.VaultPath + "-primary",
			VaultName: "primary",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		primary.Attach(archived, live)

		item, gotCfg, invalid, found := primary.GetAttachedTask(ctx, "task-shared")
		Expect(found).To(BeTrue())
		Expect(invalid).To(BeEmpty())
		Expect(gotCfg.VaultName).To(Equal(liveCfg.VaultName))
		Expect(item.Path).To(Equal("25 Tasks/Shared.md"))
	})

	It("fails closed when an attached archive is unavailable", func() {
		_, cfg, store := newVault("vault-api-attached-unavailable")
		writeVaultFile(cfg.VaultPath, "25 Tasks/archive", "not a directory")
		attached := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(attached.Build(ctx, store)).To(Succeed())
		Expect(attached.ArchiveState()).To(Equal(vaultapi.ArchiveUnavailable))
		primary := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: cfg.VaultPath + "-primary",
			VaultName: "primary",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		primary.Attach(attached)

		_, _, invalid, found := primary.GetAttachedTaskInVault(ctx, cfg.VaultName, "task-any")
		Expect(found).To(BeFalse())
		Expect(invalid).To(Equal("archive_index_unavailable"))
		_, _, invalid, found = primary.GetAttachedTask(ctx, "task-any")
		Expect(found).To(BeFalse())
		Expect(invalid).To(Equal("archive_index_unavailable"))
	})

	It("fails closed when an attached archive has not been scanned", func() {
		_, cfg, _ := newVault("vault-api-attached-not-loaded")
		attached := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(attached.ArchiveState()).To(Equal(vaultapi.ArchiveNotLoaded))
		primary := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: cfg.VaultPath + "-primary",
			VaultName: "primary",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		primary.Attach(attached)

		_, _, invalid, found := primary.GetAttachedTaskInVault(ctx, cfg.VaultName, "task-any")
		Expect(found).To(BeFalse())
		Expect(invalid).To(Equal("archive_index_unavailable"))
		_, _, invalid, found = primary.GetAttachedTask(ctx, "task-any")
		Expect(found).To(BeFalse())
		Expect(invalid).To(Equal("archive_index_unavailable"))
	})

	It("fails closed on an unreadable archived attached entry", func() {
		_, cfg, store := newVault("vault-api-attached-unreadable")
		writeVaultFile(
			cfg.VaultPath,
			"25 Tasks/archive/2026/12/01/Broken.md",
			"---\nbad: [unclosed\n---\n\nBroken\n",
		)
		attached := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(attached.Build(ctx, store)).To(Succeed())
		primary := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: cfg.VaultPath + "-primary",
			VaultName: "primary",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		primary.Attach(attached)

		_, _, invalid, found := primary.GetAttachedTaskInVault(ctx, cfg.VaultName, "Broken")
		Expect(found).To(BeFalse())
		Expect(invalid).To(Equal("unreadable frontmatter"))
		_, _, invalid, found = primary.GetAttachedTask(ctx, "Broken")
		Expect(found).To(BeFalse())
		Expect(invalid).To(Equal("unreadable frontmatter"))
	})

	It("fails closed when an archived attached page cannot be read", func() {
		_, cfg, store := newVault("vault-api-attached-read-fail")
		writeVaultFile(
			cfg.VaultPath,
			"25 Tasks/archive/2026/12/01/Delta.md",
			"---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n",
		)
		attached := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(attached.Build(ctx, store)).To(Succeed())
		Expect(os.Remove(
			filepath.Join(cfg.VaultPath, "25 Tasks", "archive", "2026", "12", "01", "Delta.md"),
		)).To(Succeed())
		primary := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: cfg.VaultPath + "-primary",
			VaultName: "primary",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		primary.Attach(attached)

		_, _, invalid, found := primary.GetAttachedTaskInVault(ctx, cfg.VaultName, "task-delta")
		Expect(found).To(BeFalse())
		Expect(invalid).To(Equal("the archived page could not be read"))
		_, _, invalid, found = primary.GetAttachedTask(ctx, "task-delta")
		Expect(found).To(BeFalse())
		Expect(invalid).To(Equal("the archived page could not be read"))
	})

	It("reports a ready archive miss as free", func() {
		_, cfg, store := newVault("vault-api-attached-miss")
		attached := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(attached.Build(ctx, store)).To(Succeed())
		primary := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: cfg.VaultPath + "-primary",
			VaultName: "primary",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		primary.Attach(attached)

		_, _, invalid, found := primary.GetAttachedTaskInVault(ctx, cfg.VaultName, "task-free")
		Expect(found).To(BeFalse())
		Expect(invalid).To(BeEmpty())
		_, _, invalid, found = primary.GetAttachedTask(ctx, "task-free")
		Expect(found).To(BeFalse())
		Expect(invalid).To(BeEmpty())
	})
})

var _ = Describe("Archive row updated_at", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		cfg       vaultapi.Config
		store     storage.PageStorage
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-archive-updated")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = storage.NewPageStorage(storageConfig)
		cfg = vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}
	})

	writeDelta := func() string {
		dir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
		file := filepath.Join(dir, "Delta.md")
		Expect(os.WriteFile(
			file,
			[]byte("---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n"),
			0o600,
		)).To(Succeed())
		return file
	}

	deltaUpdatedAt := func(index *vaultapi.Index) time.Time {
		items, _, _ := index.QueryTasks(ctx, vaultapi.TaskFilter{})
		for _, item := range items {
			if item.Path == "25 Tasks/archive/2026/12/01/Delta.md" {
				Expect(item.UpdatedAt).NotTo(BeNil())
				return *item.UpdatedAt
			}
		}
		Fail("archived row not found")
		return time.Time{}
	}

	It("stamps a working-tree archived row with the file mtime, stable across Verify", func() {
		file := writeDelta()
		info, err := os.Stat(file)
		Expect(err).NotTo(HaveOccurred())
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())

		first := deltaUpdatedAt(index)
		Expect(first.Equal(info.ModTime())).To(BeTrue(), "got %s want %s", first, info.ModTime())
		index.Verify()
		Expect(deltaUpdatedAt(index).Equal(first)).To(BeTrue())
	})

	It("stamps a git-exported archived row with the build stamp, stable across Verify", func() {
		writeDelta()
		initGitRepo(vaultPath)
		commitAll(vaultPath, "seed")
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())

		first := deltaUpdatedAt(index)
		index.Verify()
		Expect(deltaUpdatedAt(index).Equal(first)).To(BeTrue())
	})
})

var _ = Describe("Fresh read with a live context and an unreadable attached archived row", func() {
	It("returns the archived-row error from RebuildFreshQuery", func() {
		ctx := context.Background()
		primaryRoot, err := os.MkdirTemp("", "vault-api-fresh-primary")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(primaryRoot) })
		attachedRoot, err := os.MkdirTemp("", "vault-api-fresh-attached")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(attachedRoot) })
		for _, root := range []string{primaryRoot, attachedRoot} {
			Expect(os.MkdirAll(filepath.Join(root, "25 Tasks"), 0o700)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		}
		Expect(os.WriteFile(
			filepath.Join(primaryRoot, "25 Tasks", "Alpha.md"),
			[]byte("---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n"),
			0o600,
		)).To(Succeed())
		archiveDir := filepath.Join(attachedRoot, "25 Tasks", "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		archivedFile := filepath.Join(archiveDir, "Delta.md")
		Expect(os.WriteFile(
			archivedFile,
			[]byte("---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n"),
			0o600,
		)).To(Succeed())
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store := storage.NewPageStorage(storageConfig)

		primary := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: primaryRoot,
			VaultName: "primary",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		Expect(primary.Build(ctx, store)).To(Succeed())
		attached := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: attachedRoot,
			VaultName: "attached",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		Expect(attached.Build(ctx, store)).To(Succeed())
		primary.Attach(attached)
		Expect(os.Remove(archivedFile)).To(Succeed())

		items, _, _, err := primary.RebuildFreshQuery(ctx, store, vaultapi.TaskFilter{})
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Alpha"))

		listItems, excluded, _ := primary.QueryTasksForList(ctx, vaultapi.TaskFilter{}, nil)
		Expect(listItems).To(HaveLen(1))
		Expect(excluded).To(ContainElement(vaultapi.ExcludedPage{
			Vault:  "attached",
			Name:   "25 Tasks/archive/2026/12/01/Delta.md",
			Reason: "archived page could not be read",
		}))
	})
})
