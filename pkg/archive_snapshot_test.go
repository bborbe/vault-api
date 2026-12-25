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

var _ = Describe("Archive Snapshot warm start", func() {
	const build = "v1.2.3+archive"

	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		cfg       vaultapi.Config
		store     storage.PageStorage
	)

	writeArchived := func(date, name, content string) {
		dir := filepath.Join(tasksDir, "archive", filepath.FromSlash(date))
		Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o600)).To(Succeed())
	}

	exportSnapshot := func() *vaultapi.IndexSnapshot {
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		snap, _, ok := index.ExportSnapshot(build, time.Now())
		Expect(ok).To(BeTrue())
		return snap
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-archive-snapshot")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		for _, dir := range []string{"25 Tasks", "24 Goals"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o700)).To(Succeed())
		}
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"task_identifier: task-alpha",
			"status: completed",
		))
		writeArchived("2026/12/01", "Beta", taskFrontmatter(
			"task_identifier: task-beta",
			"status: completed",
		))
		writeArchived("2026/12/01", "Delta", taskFrontmatter(
			"task_identifier: task-delta",
			"status: in_progress",
		))
		writeArchived("2026/12/01", "Broken", "---\nbad: [unclosed\n---\n\nBody\n")
		initGitRepo(vaultPath)
		commitAll(vaultPath, "seed")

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

	It("restores the archive table, state and gauges from a snapshot", func() {
		snap := exportSnapshot()

		metrics := &testMetrics{reads: map[string]int64{}}
		warm := vaultapi.NewIndex(cfg, metrics)
		applied, err := warm.WarmStart(ctx, store, snap, build)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(Equal(0))

		Expect(warm.ArchiveState()).To(Equal(vaultapi.ArchiveReady))
		entry, found := warm.GetArchivedTask("Beta")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
		Expect(entry.Status).To(Equal("completed"))
		Expect(warm.ArchiveUnreadableCount()).To(Equal(1))
		Expect(warm.ArchiveNonTerminalCount()).To(Equal(1))
		Expect(metrics.archiveUnreadablePages).To(Equal(1))
		Expect(metrics.archiveNonterminalPages).To(Equal(1))
	})

	It("round-trips the archive body through Save and Load and warm-starts from it", func() {
		snap := exportSnapshot()
		snapshotDir, err := os.MkdirTemp("", "vault-api-archive-snapshot-store")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(snapshotDir) })
		snapshots := vaultapi.NewFileIndexSnapshotStore(snapshotDir, cfg.VaultName)
		Expect(snapshots.Save(ctx, snap)).To(Succeed())

		loader := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		loaded, err := snapshots.Load(ctx, loader, build)
		Expect(err).NotTo(HaveOccurred())
		Expect(loaded).NotTo(BeNil())
		Expect(loaded.Body.ArchiveState).To(Equal(vaultapi.ArchiveReady))
		Expect(loaded.Body.Archive).To(HaveLen(len(snap.Body.Archive)))
		for i := range snap.Body.Archive {
			Expect(loaded.Body.Archive[i]).To(Equal(snap.Body.Archive[i]))
		}

		warm := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		applied, err := warm.WarmStart(ctx, store, loaded, build)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(Equal(0))
		Expect(warm.ArchiveState()).To(Equal(vaultapi.ArchiveReady))
		Expect(warm.ArchiveUnreadableCount()).To(Equal(1))
		Expect(warm.ArchiveNonTerminalCount()).To(Equal(1))
	})

	It("rejects a snapshot whose archive state is not ready or is unknown", func() {
		for _, state := range []vaultapi.ArchiveState{
			vaultapi.ArchiveUnavailable,
			vaultapi.ArchiveNotLoaded,
			vaultapi.ArchiveState(99),
		} {
			snap := exportSnapshot()
			snap.Body.ArchiveState = state
			warm := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
			_, err := warm.WarmStart(ctx, store, snap, build)
			Expect(err).To(HaveOccurred(), "state %d", state)
			Expect(vaultapi.IsSnapshotRejected(err)).To(BeTrue(), "state %d", state)
		}
	})
})

var _ = Describe("Archive snapshot empty-body guard", func() {
	const build = "v1.2.3+archive-guard"

	newVault := func(live bool) (string, vaultapi.Config, storage.PageStorage) {
		vaultPath, err := os.MkdirTemp("", "vault-api-archive-guard")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Beta.md"),
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"),
			0o600,
		)).To(Succeed())
		if live {
			Expect(os.WriteFile(
				filepath.Join(tasksDir, "Alpha.md"),
				[]byte("---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n"),
				0o600,
			)).To(Succeed())
		}
		initGitRepo(vaultPath)
		commitAll(vaultPath, "seed")
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		cfg := vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}
		return vaultPath, cfg, storage.NewPageStorage(storageConfig)
	}

	It("rejects an archive-only snapshot for a vault that has live pages", func() {
		_, cfg, store := newVault(true)
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(context.Background(), store)).To(Succeed())
		snap, _, ok := index.ExportSnapshot(build, time.Now())
		Expect(ok).To(BeTrue())
		Expect(snap.Body.Archive).NotTo(BeEmpty())
		snap.Body.Tasks = nil
		snap.Body.Goals = nil
		snap.Body.Topics = nil

		warm := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		_, err := warm.WarmStart(context.Background(), store, snap, build)
		Expect(err).To(HaveOccurred())
		Expect(vaultapi.IsSnapshotRejected(err)).To(BeTrue())
	})

	It("accepts an archive-only snapshot for an all-archived vault", func() {
		_, cfg, store := newVault(false)
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(context.Background(), store)).To(Succeed())
		snap, _, ok := index.ExportSnapshot(build, time.Now())
		Expect(ok).To(BeTrue())
		Expect(snap.Body.Tasks).To(BeEmpty())
		Expect(snap.Body.Archive).NotTo(BeEmpty())

		warm := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		_, err := warm.WarmStart(context.Background(), store, snap, build)
		Expect(err).NotTo(HaveOccurred())
		Expect(warm.ArchiveState()).To(Equal(vaultapi.ArchiveReady))
		_, found := warm.GetArchivedTask("task-beta")
		Expect(found).To(BeTrue())
	})
})
