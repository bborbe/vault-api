// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"hash/fnv"
	"os"
	"path/filepath"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("Archive refresh", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		cfg       vaultapi.Config
		store     storage.PageStorage
		index     *vaultapi.Index
		metrics   *testMetrics
	)

	archiveFile := func(date, name string) string {
		return filepath.Join(tasksDir, "archive", filepath.FromSlash(date), name+".md")
	}

	writeArchived := func(date, name, content string) {
		full := archiveFile(date, name)
		Expect(os.MkdirAll(filepath.Dir(full), 0o700)).To(Succeed())
		Expect(os.WriteFile(full, []byte(content), 0o600)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-archive-refresh")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		for _, dir := range []string{"25 Tasks", "24 Goals", "23 Topics"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o700)).To(Succeed())
		}
		initGitRepo(vaultPath)

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store = storage.NewPageStorage(storageConfig)
		cfg = vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}
		metrics = &testMetrics{reads: map[string]int64{}}
		index = vaultapi.NewIndex(cfg, metrics)
	})

	It("moves a live task into the archive on one changed-set tick", func() {
		writeFile(tasksDir, "Gamma", taskFrontmatter(
			"task_identifier: task-gamma",
			"status: completed",
			"phase: execution",
		))
		commitAll(vaultPath, "seed")
		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(os.MkdirAll(filepath.Dir(archiveFile("2026/12/01", "Gamma")), 0o700)).
			To(Succeed())
		Expect(os.Rename(
			filepath.Join(tasksDir, "Gamma.md"),
			archiveFile("2026/12/01", "Gamma"),
		)).To(Succeed())
		commitAll(vaultPath, "archive gamma")

		changed, parsed, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(Equal(2))
		Expect(parsed).To(Equal(2))

		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(BeEmpty(), "the archived page is not a live row")
		_, live, _ := index.GetTask("task-gamma")
		Expect(live).To(BeFalse())

		entries := index.ArchivedEntries()
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Title).To(Equal("Gamma"))
		Expect(entries[0].Path).To(Equal("25 Tasks/archive/2026/12/01/Gamma.md"))
		Expect(entries[0].Status).To(Equal("completed"))
		Expect(index.ArchiveState()).To(Equal(vaultapi.ArchiveReady))
	})

	It("keeps the archive unavailable after an incremental upsert until a full build scans it", func() {
		Expect(os.WriteFile(filepath.Join(tasksDir, "archive"), []byte("x"), 0o600)).
			To(Succeed())
		commitAll(vaultPath, "archive path is a file")
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.ArchiveState()).To(Equal(vaultapi.ArchiveUnavailable))

		Expect(os.Remove(filepath.Join(tasksDir, "archive"))).To(Succeed())
		writeArchived("2026/12/01", "Gamma", taskFrontmatter(
			"task_identifier: task-gamma",
			"status: completed",
			"phase: execution",
		))
		commitAll(vaultPath, "archive dir with gamma")

		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.ArchiveState()).To(Equal(vaultapi.ArchiveUnavailable),
			"an incremental upsert must not mark a failed archive scan ready")
		entry, found := index.GetArchivedTask("task-gamma")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Gamma.md"))

		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.ArchiveState()).To(Equal(vaultapi.ArchiveReady))
	})

	It("restores the live row and removes the archive entry on a move back", func() {
		writeArchived("2026/12/01", "Gamma", taskFrontmatter(
			"task_identifier: task-gamma",
			"status: completed",
			"phase: execution",
		))
		commitAll(vaultPath, "seed archived")
		Expect(index.Build(ctx, store)).To(Succeed())
		_, archived := index.GetArchivedTask("task-gamma")
		Expect(archived).To(BeTrue())

		Expect(os.Rename(
			archiveFile("2026/12/01", "Gamma"),
			filepath.Join(tasksDir, "Gamma.md"),
		)).To(Succeed())
		commitAll(vaultPath, "restore gamma")

		changed, parsed, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(Equal(2))
		Expect(parsed).To(Equal(2))

		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Gamma"))
		Expect(items[0].Path).To(Equal("25 Tasks/Gamma.md"))
		Expect(index.ArchivedEntries()).To(BeEmpty())
	})

	It("ignores stray and deeper paths under the archive folder", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"task_identifier: task-alpha",
			"status: completed",
		))
		commitAll(vaultPath, "seed")
		Expect(index.Build(ctx, store)).To(Succeed())

		writeArchived("", "notes", "not a page")
		Expect(
			os.MkdirAll(filepath.Join(tasksDir, "archive", "2026", "12", "01", "deeper"), 0o700),
		).
			To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "archive", "2026", "12", "01", "deeper", "x.md"),
			[]byte("---\nstatus: next\n---\n"),
			0o600,
		)).To(Succeed())
		commitAll(vaultPath, "stray files")

		changed, parsed, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(Equal(0))
		Expect(parsed).To(Equal(0))
		Expect(index.ArchivedEntries()).To(BeEmpty())

		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Alpha"))
	})

	It("changes the fingerprint and page state on a move into the archive and back", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter("status: completed"))
		writeFile(tasksDir, "Gamma", taskFrontmatter("status: completed"))

		beforeState, beforeFP, err := vaultapi.ScanPageStateAndFingerprint(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(beforeFP.Count).To(Equal(2))
		Expect(beforeState).To(HaveKey("25 Tasks/Gamma.md"))
		Expect(beforeState).NotTo(HaveKey("25 Tasks/archive/2026/12/01/Gamma.md"))

		Expect(os.MkdirAll(filepath.Dir(archiveFile("2026/12/01", "Gamma")), 0o700)).
			To(Succeed())
		Expect(os.Rename(
			filepath.Join(tasksDir, "Gamma.md"),
			archiveFile("2026/12/01", "Gamma"),
		)).To(Succeed())

		movedState, movedFP, err := vaultapi.ScanPageStateAndFingerprint(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(movedFP.Count).To(Equal(2), "the byte count is the same")
		Expect(movedFP).NotTo(Equal(beforeFP), "the name hash moved")
		Expect(movedState).To(HaveKey("25 Tasks/archive/2026/12/01/Gamma.md"))
		Expect(movedState).NotTo(HaveKey("25 Tasks/Gamma.md"))

		plainState, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(plainState).To(Equal(movedState))
		plainFP, err := vaultapi.PageFingerprintContext(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(plainFP).To(Equal(movedFP))

		Expect(os.Rename(
			archiveFile("2026/12/01", "Gamma"),
			filepath.Join(tasksDir, "Gamma.md"),
		)).To(Succeed())
		restoredState, restoredFP, err := vaultapi.ScanPageStateAndFingerprint(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(restoredFP).NotTo(Equal(movedFP))
		Expect(restoredState).To(HaveKey("25 Tasks/Gamma.md"))
		Expect(restoredState).NotTo(HaveKey("25 Tasks/archive/2026/12/01/Gamma.md"))
	})

	It("leaves a vault with no archive folder unchanged", func() {
		content := taskFrontmatter("task_identifier: task-alpha", "status: in_progress")
		writeFile(tasksDir, "Alpha", content)

		fp, err := vaultapi.PageFingerprintContext(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		state, scannedFP, err := vaultapi.ScanPageStateAndFingerprint(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(scannedFP).To(Equal(fp))

		info, err := os.Stat(filepath.Join(tasksDir, "Alpha.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(vaultapi.PageState{
			"25 Tasks/Alpha.md": {
				Size:    info.Size(),
				ModTime: info.ModTime(),
			},
		}))

		digest := fnv.New64a()
		_, _ = digest.Write([]byte("25 Tasks"))
		_, _ = digest.Write([]byte{0})
		_, _ = digest.Write([]byte("Alpha.md"))
		_, _ = digest.Write([]byte{0})
		Expect(fp).To(Equal(vaultapi.Fingerprint{
			MaxModTime: info.ModTime(),
			Count:      1,
			TotalSize:  info.Size(),
			NameHash:   digest.Sum64(),
		}))

		Expect(index.Build(ctx, store)).To(Succeed())
		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(0))
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Alpha"))
		Expect(items[0].Path).To(Equal("25 Tasks/Alpha.md"))
	})
})
