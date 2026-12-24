// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"os"
	"path/filepath"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func storageForArchiveTest() storage.PageStorage {
	config := storage.DefaultConfig()
	config.TasksDir = "25 Tasks"
	config.GoalsDir = "24 Goals"
	return storage.NewPageStorage(config)
}

var _ = Describe("Archive path matching", func() {
	DescribeTable(
		"parseArchivePath accepts the exact archive layout",
		func(rel, wantDateDir, wantName string) {
			dateDir, name, ok := parseArchivePath("25 Tasks", rel)
			Expect(ok).To(BeTrue())
			Expect(dateDir).To(Equal(wantDateDir))
			Expect(name).To(Equal(wantName))
		},
		Entry(
			"date directory and page",
			"25 Tasks/archive/2026/12/01/Beta.md",
			"25 Tasks/archive/2026/12/01",
			"Beta",
		),
		Entry(
			"page name with spaces",
			"25 Tasks/archive/2026/01/31/Beta Task.md",
			"25 Tasks/archive/2026/01/31",
			"Beta Task",
		),
	)

	DescribeTable(
		"parseArchivePath rejects every other shape under the tasks dir",
		func(rel string) {
			_, _, ok := parseArchivePath("25 Tasks", rel)
			Expect(ok).To(BeFalse(), "rel=%q", rel)
		},
		Entry("archive root page", "25 Tasks/archive/notes.md"),
		Entry("deeper nested page", "25 Tasks/archive/2026/12/01/deeper/x.md"),
		Entry("non-numeric year", "25 Tasks/archive/abcd/12/01/x.md"),
		Entry("short month", "25 Tasks/archive/2026/1/01/x.md"),
		Entry("long day", "25 Tasks/archive/2026/12/001/x.md"),
		Entry("missing .md suffix", "25 Tasks/archive/2026/12/01/x.txt"),
		Entry("empty stem", "25 Tasks/archive/2026/12/01/.md"),
		Entry("traversal segment", "25 Tasks/archive/2026/12/01/../x.md"),
		Entry("dot-dot inside name", "25 Tasks/archive/2026/12/01/x..y.md"),
		Entry("backslash in name", `25 Tasks/archive/2026/12/01/x\y.md`),
		Entry("live top-level page", "25 Tasks/Beta.md"),
		Entry("other directory", "24 Goals/archive/2026/12/01/x.md"),
		Entry("extra segment", "25 Tasks/archive/2026/12/01/x.md/extra"),
	)

	It("archivePath builds the vault-relative path from the date directory or subpath", func() {
		Expect(archivePath("25 Tasks", "25 Tasks/archive/2026/12/01", "Beta")).
			To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
		Expect(archivePath("25 Tasks", "2026/12/01", "Beta")).
			To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
	})
})

var _ = Describe("Archive scan", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		index     *Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-archive-scan")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		index = NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("treats a missing archive folder as an empty ready archive", func() {
		entries, unreadable, err := index.scanArchive(ctx, vaultPath, "")
		Expect(err).To(BeNil())
		Expect(entries).To(BeEmpty())
		Expect(unreadable).To(Equal(0))
	})

	It("reports an error when the archive path is a regular file", func() {
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "archive"),
			[]byte("not a directory"),
			0o600,
		)).To(Succeed())
		_, _, err := index.scanArchive(ctx, vaultPath, "")
		Expect(err).NotTo(BeNil())
	})

	It("retains an unreadable entry with its raw bytes and an unknown-status entry", func() {
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		broken := []byte(
			"---\ntask_identifier: 11111111-2222-3333-4444-555555555555\nbad: [unclosed\n---\nBody\n",
		)
		Expect(os.WriteFile(filepath.Join(archiveDir, "Broken.md"), broken, 0o600)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Odd.md"),
			[]byte("---\nstatus: sideways\n---\nBody\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Beta.md"),
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\nBody\n"),
			0o600,
		)).To(Succeed())

		entries, unreadable, err := index.scanArchive(ctx, vaultPath, "")
		Expect(err).To(BeNil())
		Expect(unreadable).To(Equal(2))
		brokenEntry, ok := entries["Broken"]
		Expect(ok).To(BeTrue())
		Expect(brokenEntry.Unreadable).To(BeTrue())
		Expect(brokenEntry.Status).To(Equal(""))
		Expect(brokenEntry.TaskIdentifier).To(Equal(""))
		Expect(brokenEntry.Raw).To(Equal(broken))
		Expect(brokenEntry.Path).To(Equal("25 Tasks/archive/2026/12/01/Broken.md"))

		oddEntry, ok := entries["Odd"]
		Expect(ok).To(BeTrue())
		Expect(oddEntry.Unreadable).To(BeTrue())
		Expect(oddEntry.Raw).NotTo(BeEmpty())

		betaEntry, ok := entries["task-beta"]
		Expect(ok).To(BeTrue())
		Expect(betaEntry.Unreadable).To(BeFalse())
		Expect(betaEntry.Status).To(Equal("completed"))
		Expect(betaEntry.TaskIdentifier).To(Equal("task-beta"))
		Expect(betaEntry.Raw).To(BeNil())
		Expect(entries["Beta"].Path).To(Equal(betaEntry.Path))
		Expect(entries["beta"].Path).To(Equal(betaEntry.Path))
	})

	It("resolves an unreadable entry by bytes carried only in its broken content", func() {
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		identifier := "11111111-2222-3333-4444-555555555555"
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Broken.md"),
			[]byte("---\ntask_identifier: "+identifier+"\nbad: [unclosed\n---\nBody\n"),
			0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, storageForArchiveTest())).To(Succeed())

		entry, found := index.GetArchivedTask(identifier)
		Expect(found).To(BeTrue())
		Expect(entry.Unreadable).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Broken.md"))
	})
})
