// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/ops"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"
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

	It("treats a missing archive folder as an empty scan", func() {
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
		byKey := archiveKeyMap(entries)
		at := func(key string) ArchiveEntry {
			idx, ok := byKey[key]
			Expect(ok).To(BeTrue(), key)
			return entries[idx]
		}
		brokenEntry := at("Broken")
		Expect(brokenEntry.Unreadable).To(BeTrue())
		Expect(brokenEntry.Status).To(Equal(""))
		Expect(brokenEntry.TaskIdentifier).To(Equal(""))
		Expect(string(brokenEntry.Raw)).To(Equal(
			"task_identifier: 11111111-2222-3333-4444-555555555555\nbad: [unclosed\n",
		))
		Expect(brokenEntry.Path).To(Equal("25 Tasks/archive/2026/12/01/Broken.md"))

		oddEntry := at("Odd")
		Expect(oddEntry.Unreadable).To(BeTrue())
		Expect(oddEntry.Raw).NotTo(BeEmpty())

		betaEntry := at("task-beta")
		Expect(betaEntry.Unreadable).To(BeFalse())
		Expect(betaEntry.Status).To(Equal("completed"))
		Expect(betaEntry.TaskIdentifier).To(Equal("task-beta"))
		Expect(betaEntry.Raw).To(BeNil())
		Expect(at("Beta").Path).To(Equal(betaEntry.Path))
		Expect(at("beta").Path).To(Equal(betaEntry.Path))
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

	It("matches an unreadable identifier exactly, never a substring or another field", func() {
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Partial.md"),
			[]byte("---\ntask_identifier: task-12\nbad: [unclosed\n---\nBody\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "OtherField.md"),
			[]byte("---\ntask_identifier: task-a\nnote: task-b\nbad: [unclosed\n---\nBody\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Unclosed.md"),
			[]byte("---\ntask_identifier: task-c\nBody line without colon\nnote: task-body\n"),
			0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, storageForArchiveTest())).To(Succeed())

		// A partial id never matches task-12.
		_, found := index.GetArchivedTask("task-1")
		Expect(found).To(BeFalse())
		entry, found := index.GetArchivedTask("task-12")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Partial.md"))
		// An id in another field never matches.
		_, found = index.GetArchivedTask("task-b")
		Expect(found).To(BeFalse())
		entry, found = index.GetArchivedTask("task-a")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/OtherField.md"))
		// Without a closing fence only frontmatter lines are searched.
		entry, found = index.GetArchivedTask("task-c")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Unclosed.md"))
		_, found = index.GetArchivedTask("task-body")
		Expect(found).To(BeFalse())
	})

	It("stops the unclosed region at a colon-bearing body line whose key has prose shape", func() {
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Unclosed.md"),
			[]byte(
				"---\ntask_identifier: task-c\nThis line: body text with a colon\ntask_identifier: ghost\n",
			),
			0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, storageForArchiveTest())).To(Succeed())
		entry, found := index.GetArchivedTask("task-c")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Unclosed.md"))
		_, found = index.GetArchivedTask("ghost")
		Expect(found).To(BeFalse())
	})

	It("keeps a block scalar and a wrapped scalar inside the unreadable region", func() {
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Block.md"),
			[]byte(
				"---\ndescription: |\n  first line\n  second line\ntask_identifier: task-block\nbad: [unclosed\n---\nBody\n",
			),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Wrapped.md"),
			[]byte(
				"---\ndescription: a long scalar\n  wrapped continuation\ntask_identifier: task-wrap\nstatus: sideways\n---\nBody\n",
			),
			0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, storageForArchiveTest())).To(Succeed())

		entry, found := index.GetArchivedTask("task-block")
		Expect(found).To(BeTrue())
		Expect(entry.Unreadable).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Block.md"))

		entry, found = index.GetArchivedTask("task-wrap")
		Expect(found).To(BeTrue())
		Expect(entry.Unreadable).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Wrapped.md"))
	})
})

var _ = Describe("Archive table determinism", func() {
	entryAt := func(date, name, identifier, status string) ArchiveEntry {
		return ArchiveEntry{
			TaskIdentifier: identifier,
			Title:          name,
			Slug:           slugify(name),
			Path:           "25 Tasks/archive/2026/" + date + "/" + name + ".md",
			Status:         status,
		}
	}

	keys := []string{
		"Dup", "dup", "Other", "other", "id-1", "shared",
		"25 Tasks/archive/2026/12/01/Dup.md",
		"25 Tasks/archive/2026/12/02/Dup.md",
		"25 Tasks/archive/2026/12/01/Other.md",
		"25 Tasks/archive/2026/12/02/Other.md",
	}

	tableOf := func(index *Index) map[string]ArchiveEntry {
		out := make(map[string]ArchiveEntry, len(keys))
		for _, key := range keys {
			if entry, found := index.GetArchivedTask(key); found {
				out[key] = entry
			}
		}
		return out
	}

	It("gives the same table as a full scan for any order of upserts and removes", func() {
		first := entryAt("12/01", "Dup", "", "completed")
		second := entryAt("12/02", "Dup", "", "in_progress")
		otherFirst := entryAt("12/01", "Other", "id-1", "completed")
		otherSecond := entryAt("12/02", "Other", "id-1", "completed")

		full := NewIndex(
			Config{VaultPath: "/tmp/vault", VaultName: "test", TasksDir: "25 Tasks"},
			NewNoopMetrics(),
		)
		full.setArchiveLocked(archiveByPathOf([]ArchiveEntry{
			first, second, otherFirst, otherSecond,
		}))
		wantTable := tableOf(full)
		wantEntries := full.ArchivedEntries()

		orders := [][]func(*Index){
			{
				func(i *Index) { i.upsertArchiveEntry(first) },
				func(i *Index) { i.upsertArchiveEntry(second) },
				func(i *Index) { i.upsertArchiveEntry(otherFirst) },
				func(i *Index) { i.upsertArchiveEntry(otherSecond) },
			},
			{
				func(i *Index) { i.upsertArchiveEntry(second) },
				func(i *Index) { i.upsertArchiveEntry(first) },
				func(i *Index) { i.upsertArchiveEntry(otherSecond) },
				func(i *Index) { i.upsertArchiveEntry(otherFirst) },
			},
			{
				func(i *Index) { i.upsertArchiveEntry(second) },
				func(i *Index) { i.upsertArchiveEntry(first) },
				func(i *Index) { i.RemoveArchivePath(first.Path) },
				func(i *Index) { i.upsertArchiveEntry(first) },
				func(i *Index) { i.upsertArchiveEntry(otherFirst) },
				func(i *Index) { i.upsertArchiveEntry(otherSecond) },
			},
		}
		for n, apply := range orders {
			index := NewIndex(
				Config{VaultPath: "/tmp/vault", VaultName: "test", TasksDir: "25 Tasks"},
				NewNoopMetrics(),
			)
			for _, step := range apply {
				step(index)
			}
			Expect(tableOf(index)).To(Equal(wantTable), "order %d", n)
			Expect(index.ArchivedEntries()).To(Equal(wantEntries), "order %d", n)
			Expect(
				index.ArchiveUnreadableCount(),
			).To(Equal(full.ArchiveUnreadableCount()), "order %d", n)
			Expect(
				index.ArchiveNonTerminalCount(),
			).To(Equal(full.ArchiveNonTerminalCount()), "order %d", n)
		}
	})

	It("restores a shared title key to the surviving page when the later page is removed", func() {
		first := entryAt("12/01", "Dup", "", "completed")
		second := entryAt("12/02", "Dup", "", "completed")
		index := NewIndex(
			Config{VaultPath: "/tmp/vault", VaultName: "test", TasksDir: "25 Tasks"},
			NewNoopMetrics(),
		)
		index.upsertArchiveEntry(first)
		index.upsertArchiveEntry(second)
		entry, found := index.GetArchivedTask("Dup")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal(second.Path))

		index.RemoveArchivePath(second.Path)
		entry, found = index.GetArchivedTask("Dup")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal(first.Path))
		Expect(index.ArchivedEntries()).To(HaveLen(1))
	})
})

var _ = Describe("Archive snapshot restore", func() {
	It(
		"restores an archive RefreshSeen entry with the archive flag and a live one without",
		func() {
			index := NewIndex(Config{
				VaultPath: "/tmp/vault",
				VaultName: "test",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
			}, NewNoopMetrics())
			index.installSnapshot(&IndexSnapshot{
				Body: IndexSnapshotBody{
					ArchiveState: ArchiveReady,
					RefreshSeen: []IndexSnapshotPage{
						{Dir: "25 Tasks/archive/2026/12/01", Name: "Gamma"},
						{Dir: "25 Tasks", Name: "Alpha"},
					},
				},
			}, "")
			_, archived := index.refreshSeen[changedPage{
				dir: "25 Tasks/archive/2026/12/01", name: "Gamma", archive: true,
			}]
			Expect(archived).To(BeTrue())
			_, live := index.refreshSeen[changedPage{dir: "25 Tasks", name: "Alpha"}]
			Expect(live).To(BeTrue())
			Expect(index.ArchiveState()).To(Equal(ArchiveReady))
		},
	)

	It("rejects a restored archive entry whose SourceHead is not a commit id", func() {
		index := NewIndex(Config{
			VaultPath: "/tmp/vault",
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
		for _, head := range []string{"not-a-sha", "--output=/tmp/x", "abc"} {
			err := index.validateRestoredPages(context.Background(), &IndexSnapshot{
				Body: IndexSnapshotBody{Archive: []ArchiveEntry{{
					Path:       "25 Tasks/archive/2026/12/01/Gamma.md",
					Title:      "Gamma",
					Slug:       "gamma",
					SourceHead: head,
				}}},
			})
			Expect(err).NotTo(BeNil(), "head %q", head)
			Expect(IsSnapshotRejected(err)).To(BeTrue(), "head %q", head)
		}
		Expect(index.validateRestoredPages(context.Background(), &IndexSnapshot{
			Body: IndexSnapshotBody{Archive: []ArchiveEntry{{
				Path:       "25 Tasks/archive/2026/12/01/Gamma.md",
				Title:      "Gamma",
				Slug:       "gamma",
				SourceHead: "0123456789abcdef0123456789abcdef01234567",
			}}},
		})).NotTo(HaveOccurred())
	})

	It("rejects a non-canonical archive path or a slug that is not the page slug", func() {
		index := NewIndex(Config{
			VaultPath: "/tmp/vault",
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
		err := index.validateRestoredPages(context.Background(), &IndexSnapshot{
			Body: IndexSnapshotBody{Archive: []ArchiveEntry{{
				Path:  "/25 Tasks/archive/2026/12/01/Gamma.md",
				Title: "Gamma",
				Slug:  "gamma",
			}}},
		})
		Expect(err).NotTo(BeNil())
		Expect(IsSnapshotRejected(err)).To(BeTrue())
		err = index.validateRestoredPages(context.Background(), &IndexSnapshot{
			Body: IndexSnapshotBody{Archive: []ArchiveEntry{{
				Path:  "25 Tasks/archive/2026/12/01/Gamma.md",
				Title: "Gamma",
				Slug:  "wrong-slug",
			}}},
		})
		Expect(err).NotTo(BeNil())
		Expect(IsSnapshotRejected(err)).To(BeTrue())
	})
})

var _ = Describe("Fresh read with an unreadable archived row", func() {
	It("reports a query with an unreadable archived non-terminal row as not ok", func() {
		ctx := context.Background()
		index := NewIndex(Config{
			VaultPath: "/tmp/vault-missing-archive-page",
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
		index.installSnapshot(&IndexSnapshot{
			Body: IndexSnapshotBody{
				ArchiveState: ArchiveReady,
				Archive: []ArchiveEntry{{
					TaskIdentifier: "task-delta",
					Title:          "Delta",
					Slug:           "delta",
					Path:           "25 Tasks/archive/2026/12/01/Delta.md",
					Status:         "in_progress",
				}},
			},
		}, "")
		_, _, _, ok := index.queryTasksChecked(ctx, TaskFilter{})
		Expect(ok).To(BeFalse())
		// The cached path keeps serving the live rows while naming the gap in
		// excluded/warnings (the task list never answers 503 because of the
		// archive; spec 003 Desired Behavior 4).
		_, _, _, _, ok = index.TaskPartRows(ctx, TaskFilter{}, 0)
		Expect(ok).To(BeTrue())
		_, excluded, _ := index.QueryTasksForList(ctx, TaskFilter{}, nil)
		Expect(excluded).To(ContainElement(ExcludedPage{
			Vault:  "test",
			Name:   "25 Tasks/archive/2026/12/01/Delta.md",
			Reason: "archived page could not be read",
		}))
	})
})

var _ = Describe("Build root head", func() {
	It("records the commit it exported on the build root", func() {
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-build-root")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "25 Tasks", "Alpha.md"),
			[]byte("---\nstatus: in_progress\n---\n\nAlpha\n"),
			0o600,
		)).To(Succeed())
		runGitTestCmd(ctx, vaultPath, "init", "-q")
		runGitTestCmd(ctx, vaultPath, "config", "user.email", "test@local")
		runGitTestCmd(ctx, vaultPath, "config", "user.name", "test")
		runGitTestCmd(ctx, vaultPath, "add", "-A")
		runGitTestCmd(ctx, vaultPath, "commit", "-qm", "seed")
		head := ResolveHead(vaultPath)
		Expect(head).NotTo(BeEmpty())

		index := NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
		root, failure := index.buildRootFor(ctx, head)
		Expect(failure).To(BeNil())
		Expect(root.cleanup).NotTo(BeNil())
		DeferCleanup(root.cleanup)
		Expect(root.head).To(Equal(head))
	})
})

func runGitTestCmd(ctx context.Context, dir string, args ...string) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	Expect(err).To(BeNil(), "git %v: %s", args, string(out))
}

var _ = Describe("Archive tasks dir normalisation", func() {
	It("accepts a tasks dir with a leading ./ and builds the same path", func() {
		dateDir, name, ok := parseArchivePath(
			"./25 Tasks", "25 Tasks/archive/2026/12/01/Gamma.md",
		)
		Expect(ok).To(BeTrue())
		Expect(dateDir).To(Equal("25 Tasks/archive/2026/12/01"))
		Expect(name).To(Equal("Gamma"))
		Expect(archivePath("./25 Tasks", "2026/12/01", "Gamma")).
			To(Equal("25 Tasks/archive/2026/12/01/Gamma.md"))
	})

	It("classifies a watcher event for an archive page with a ./ tasks dir", func() {
		index := NewIndex(Config{
			VaultPath: "/tmp/vault",
			VaultName: "test",
			TasksDir:  "./25 Tasks",
		}, NewNoopMetrics())
		dateDir, name, archive, ignored := index.taskEventPath(ops.WatchEvent{
			Event: "created",
			Type:  "task",
			Name:  "Gamma",
			Path:  "25 Tasks/archive/2026/12/01/Gamma.md",
		})
		Expect(ignored).To(BeFalse())
		Expect(archive).To(BeTrue())
		Expect(dateDir).To(Equal("25 Tasks/archive/2026/12/01"))
		Expect(name).To(Equal("Gamma"))
	})
})

var _ = Describe("Archive task type filter", func() {
	It("matches no archived row for an empty task type filter", func() {
		empty := TaskItem{TaskType: ""}
		Expect(taskMatchesFilter(empty, TaskFilter{TaskTypes: []string{""}})).To(BeFalse())
		Expect(taskMatchesFilter(empty, TaskFilter{TaskTypes: []string{"llm"}})).To(BeFalse())
		llm := TaskItem{TaskType: "llm"}
		Expect(taskMatchesFilter(llm, TaskFilter{TaskTypes: []string{"llm"}})).To(BeTrue())
	})
})

var _ = Describe("Archive page file rule", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		index     *Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-archive-file-rule")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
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

	It("marks the archive unavailable when the archive root is a symlink", func() {
		realArchive := filepath.Join(vaultPath, "real-archive", "2026", "12", "01")
		Expect(os.MkdirAll(realArchive, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(realArchive, "Beta.md"),
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\nBody\n"),
			0o600,
		)).To(Succeed())
		Expect(os.Symlink(
			filepath.Join(vaultPath, "real-archive"),
			filepath.Join(tasksDir, "archive"),
		)).To(Succeed())
		_, _, err := index.scanArchive(ctx, vaultPath, "")
		Expect(err).NotTo(BeNil())
		Expect(index.Build(ctx, storageForArchiveTest())).To(Succeed())
		Expect(index.ArchiveState()).To(Equal(ArchiveUnavailable))
		_, found := index.GetArchivedTask("task-beta")
		Expect(found).To(BeFalse())
	})

	It("skips a symlinked archived page in the scan", func() {
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		target := filepath.Join(vaultPath, "target.md")
		Expect(os.WriteFile(
			target, []byte("---\nstatus: completed\n---\n\nTarget\n"), 0o600,
		)).To(Succeed())
		Expect(os.Symlink(target, filepath.Join(archiveDir, "Link.md"))).To(Succeed())
		entries, _, err := index.scanArchive(ctx, vaultPath, "")
		Expect(err).To(BeNil())
		Expect(entries).To(BeEmpty())
	})

	It("skips a symlink resolving outside the vault in the scan", func() {
		outside, err := os.MkdirTemp("", "vault-api-archive-outside")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(outside) })
		target := filepath.Join(outside, "Outside.md")
		Expect(os.WriteFile(
			target, []byte("---\nstatus: completed\n---\n\nOutside\n"), 0o600,
		)).To(Succeed())
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.Symlink(target, filepath.Join(archiveDir, "Outside.md"))).To(Succeed())
		entries, _, err := index.scanArchive(ctx, vaultPath, "")
		Expect(err).To(BeNil())
		Expect(entries).To(BeEmpty())
	})

	It("skips a named pipe in the scan and refuses it on the incremental read", func() {
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		fifo := filepath.Join(archiveDir, "Pipe.md")
		Expect(unix.Mkfifo(fifo, 0o600)).To(Succeed())
		entries, _, err := index.scanArchive(ctx, vaultPath, "")
		Expect(err).To(BeNil())
		Expect(entries).To(BeEmpty())
		_, outcome := index.readArchiveEntry(ctx, "25 Tasks/archive/2026/12/01", "Pipe", fifo)
		Expect(outcome).To(Equal(archiveReadNotRegular))
	})

	It("refuses symlinks on the incremental read path", func() {
		outside, err := os.MkdirTemp("", "vault-api-archive-outside-read")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(outside) })
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		insideTarget := filepath.Join(vaultPath, "inside.md")
		outsideTarget := filepath.Join(outside, "outside.md")
		for _, target := range []string{insideTarget, outsideTarget} {
			Expect(os.WriteFile(
				target, []byte("---\nstatus: completed\n---\nBody\n"), 0o600,
			)).To(Succeed())
		}
		for name, target := range map[string]string{
			"Inside":  insideTarget,
			"Outside": outsideTarget,
		} {
			link := filepath.Join(archiveDir, name+".md")
			Expect(os.Symlink(target, link)).To(Succeed())
			_, outcome := index.readArchiveEntry(
				ctx, "25 Tasks/archive/2026/12/01", name, link,
			)
			Expect(outcome).To(Equal(archiveReadNotRegular), name)
		}
	})

	It("refuses to read a symlinked archived page on demand", func() {
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		target := filepath.Join(vaultPath, "target.md")
		Expect(os.WriteFile(
			target, []byte("---\nstatus: completed\n---\nBody\n"), 0o600,
		)).To(Succeed())
		Expect(os.Symlink(target, filepath.Join(archiveDir, "Link.md"))).To(Succeed())
		_, err := index.ArchivedPage(ctx, ArchiveEntry{
			Title: "Link",
			Slug:  "link",
			Path:  "25 Tasks/archive/2026/12/01/Link.md",
		})
		Expect(err).NotTo(BeNil())
	})

	It("drops a held archive entry when a refresh sees a symlink at its path", func() {
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		pagePath := filepath.Join(archiveDir, "Beta.md")
		Expect(os.WriteFile(
			pagePath,
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\nBody\n"),
			0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, storageForArchiveTest())).To(Succeed())
		Expect(index.ArchivedEntries()).To(HaveLen(1))
		Expect(os.Remove(pagePath)).To(Succeed())
		target := filepath.Join(vaultPath, "target.md")
		Expect(os.WriteFile(
			target, []byte("---\nstatus: completed\n---\nBody\n"), 0o600,
		)).To(Succeed())
		Expect(os.Symlink(target, pagePath)).To(Succeed())

		batch := index.newRefreshBatch()
		Expect(index.applyChangedPage(ctx, storageForArchiveTest(), changedPage{
			dir:     "25 Tasks/archive/2026/12/01",
			name:    "Beta",
			archive: true,
		}, batch)).To(BeTrue())
		batch.commit()
		Expect(index.ArchivedEntries()).To(BeEmpty())
	})
})

var _ = Describe("Archive rebuild adopt", func() {
	It("takes the replacement's archive table and state", func() {
		cfg := Config{
			VaultPath: "/tmp/vault",
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}
		primary := NewIndex(cfg, NewNoopMetrics())
		primary.installSnapshot(&IndexSnapshot{
			Body: IndexSnapshotBody{
				ArchiveState: ArchiveReady,
				Archive: []ArchiveEntry{{
					TaskIdentifier: "task-old",
					Title:          "Old",
					Slug:           "old",
					Path:           "25 Tasks/archive/2026/12/01/Old.md",
					Status:         "completed",
				}},
			},
		}, "")
		replacement := NewIndex(cfg, NewNoopMetrics())
		replacement.installSnapshot(&IndexSnapshot{
			Body: IndexSnapshotBody{
				ArchiveState: ArchiveReady,
				Archive: []ArchiveEntry{{
					TaskIdentifier: "task-new",
					Title:          "New",
					Slug:           "new",
					Path:           "25 Tasks/archive/2026/12/01/New.md",
					Status:         "completed",
				}},
			},
		}, "")

		Expect(primary.adopt(replacement, primary.currentGeneration())).To(BeTrue())
		entries := primary.ArchivedEntries()
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].TaskIdentifier).To(Equal("task-new"))
		Expect(primary.ArchiveState()).To(Equal(ArchiveReady))
		_, found := primary.GetArchivedTask("task-new")
		Expect(found).To(BeTrue())
		_, found = primary.GetArchivedTask("task-old")
		Expect(found).To(BeFalse())
	})
})

var _ = Describe("Archive recovery on an ordinary refresh", func() {
	It("rescans the archive on refresh after the read error is gone, without a full build", func() {
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-archive-recover")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Alpha.md"),
			[]byte("---\ntask_identifier: task-alpha\nstatus: completed\n---\n\nAlpha\n"),
			0o600,
		)).To(Succeed())
		runGitTestCmd(ctx, vaultPath, "init")
		runGitTestCmd(ctx, vaultPath, "config", "user.email", "test@example.invalid")
		runGitTestCmd(ctx, vaultPath, "config", "user.name", "test")
		runGitTestCmd(ctx, vaultPath, "add", ".")
		runGitTestCmd(ctx, vaultPath, "commit", "-m", "seed")

		index := NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
		Expect(index.Build(ctx, storageForArchiveTest())).To(Succeed())
		Expect(index.ArchiveState()).To(Equal(ArchiveReady))

		// Model the archive scan having failed: unavailable with an empty table.
		index.mu.Lock()
		index.setArchiveLocked(map[string]ArchiveEntry{})
		index.archiveState = ArchiveUnavailable
		index.mu.Unlock()

		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Beta.md"),
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"),
			0o600,
		)).To(Succeed())
		runGitTestCmd(ctx, vaultPath, "add", ".")
		runGitTestCmd(ctx, vaultPath, "commit", "-m", "archive page")

		_, _, err = index.RefreshChangedNoFingerprint(ctx, storageForArchiveTest())
		Expect(err).To(BeNil())
		Expect(index.ArchiveState()).To(Equal(ArchiveReady))
		entry, found := index.GetArchivedTask("task-beta")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
	})
})

var _ = Describe("Archive gap state", func() {
	newIndexWithGap := func() (*Index, string) {
		vaultPath, err := os.MkdirTemp("", "vault-api-archive-gap")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		delta := filepath.Join(archiveDir, "Delta.md")
		Expect(os.WriteFile(
			delta,
			[]byte("---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n"),
			0o600,
		)).To(Succeed())
		index := NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
		Expect(index.Build(context.Background(), storageForArchiveTest())).To(Succeed())
		return index, delta
	}

	It("leaves a recorded gap unchanged when the probe is cancelled", func() {
		ctx := context.Background()
		index, delta := newIndexWithGap()
		Expect(os.Remove(delta)).To(Succeed())

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		// A cancelled first probe records nothing and clears nothing.
		Expect(index.archiveGaps(cancelled, TaskFilter{})).To(BeEmpty())
		index.mu.RLock()
		Expect(index.archiveGapReady).To(BeFalse())
		Expect(index.archiveGapVersion).To(Equal(uint64(0)))
		index.mu.RUnlock()

		gaps := index.archiveGaps(ctx, TaskFilter{})
		Expect(gaps).To(HaveLen(1))
		index.mu.RLock()
		version := index.archiveGapVersion
		key := index.archiveGapKey
		recorded := len(index.archiveGapExcluded)
		index.mu.RUnlock()
		Expect(version).To(Equal(uint64(1)))

		// A cancelled probe after a recorded gap serves the recorded gap and
		// leaves its signature and version unchanged.
		Expect(index.archiveGaps(cancelled, TaskFilter{})).To(HaveLen(1))
		index.mu.RLock()
		Expect(index.archiveGapVersion).To(Equal(version))
		Expect(index.archiveGapKey).To(Equal(key))
		Expect(index.archiveGapExcluded).To(HaveLen(recorded))
		index.mu.RUnlock()
	})

	It(
		"bumps only the gap version, never the build generation, and caches the probe per archive generation",
		func() {
			ctx := context.Background()
			index, delta := newIndexWithGap()
			Expect(os.Remove(delta)).To(Succeed())
			genBefore := index.currentGeneration()
			Expect(index.archiveGaps(ctx, TaskFilter{})).To(HaveLen(1))
			Expect(index.currentGeneration()).To(Equal(genBefore))
			index.mu.RLock()
			Expect(index.archiveGapVersion).To(Equal(uint64(1)))
			archiveGen := index.archiveGeneration
			byPath := index.archiveByPath
			index.mu.RUnlock()

			// Restoring the file without an archive change keeps the cached probe.
			Expect(os.WriteFile(
				delta,
				[]byte("---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n"),
				0o600,
			)).To(Succeed())
			Expect(index.archiveGaps(ctx, TaskFilter{})).To(HaveLen(1))
			index.mu.RLock()
			Expect(index.archiveGeneration).To(Equal(archiveGen))
			index.mu.RUnlock()

			// An archive change bumps archiveGeneration; the next probe sees the file
			// is readable and clears the gap without touching the build generation.
			index.mu.Lock()
			index.setArchiveLocked(byPath)
			index.mu.Unlock()
			Expect(index.archiveGaps(ctx, TaskFilter{})).To(BeEmpty())
			Expect(index.currentGeneration()).To(Equal(genBefore))
			index.mu.RLock()
			Expect(index.archiveGapVersion).To(Equal(uint64(2)))
			index.mu.RUnlock()
		},
	)

	It("throttles the archive rescan with the injected clock", func() {
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-archive-rescan-clock")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "archive"), []byte("x"), 0o600,
		)).To(Succeed())
		clock := libtime.NewCurrentDateTime()
		start := libtime.NewDateTime(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		clock.SetNow(start)
		index := NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
		index.SetClock(clock)
		Expect(index.Build(ctx, storageForArchiveTest())).To(Succeed())
		Expect(index.ArchiveState()).To(Equal(ArchiveUnavailable))

		Expect(os.Remove(filepath.Join(tasksDir, "archive"))).To(Succeed())
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Beta.md"),
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"),
			0o600,
		)).To(Succeed())
		index.mu.Lock()
		index.archiveScanAttempt = start.Time()
		index.mu.Unlock()

		index.retryArchiveScan(ctx)
		Expect(index.ArchiveState()).To(Equal(ArchiveUnavailable))
		clock.SetNow(libtime.NewDateTime(2026, 12, 1, 12, 1, 1, 0, time.UTC))
		index.retryArchiveScan(ctx)
		Expect(index.ArchiveState()).To(Equal(ArchiveReady))
		_, found := index.GetArchivedTask("task-beta")
		Expect(found).To(BeTrue())
	})
})

var _ = Describe("Archive page change batching", func() {
	It("rebuilds the derived archive table once per tick, not once per page", func() {
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-archive-batch")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Gone.md"),
			[]byte("---\ntask_identifier: task-gone\nstatus: completed\n---\n\nGone\n"),
			0o600,
		)).To(Succeed())
		index := NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
		Expect(index.Build(ctx, storageForArchiveTest())).To(Succeed())
		for _, name := range []string{"One", "Two"} {
			Expect(os.WriteFile(
				filepath.Join(archiveDir, name+".md"),
				[]byte("---\ntask_identifier: task-"+name+"\nstatus: completed\n---\n\n"+name+"\n"),
				0o600,
			)).To(Succeed())
		}
		index.mu.RLock()
		archiveGen := index.archiveGeneration
		index.mu.RUnlock()

		Expect(ApplyPageChanges(ctx, index, storageForArchiveTest(), []PageChange{
			{Name: "Gone", Path: "25 Tasks/archive/2026/12/01/Gone.md", Deleted: true},
			{Name: "One", Path: "25 Tasks/archive/2026/12/01/One.md"},
			{Name: "Two", Path: "25 Tasks/archive/2026/12/01/Two.md"},
		})).To(BeTrue())
		index.mu.RLock()
		Expect(index.archiveGeneration).To(Equal(archiveGen + 1))
		index.mu.RUnlock()
		Expect(index.ArchivedEntries()).To(HaveLen(2))
	})
})

var _ = Describe("Archive filter parity", func() {
	It("matches every TaskFilter field the live path matches", func() {
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		later := now.Add(time.Hour)
		future := now.Add(48 * time.Hour)
		cluster := "c1"
		flagTrue := true
		flagFalse := false
		item := TaskItem{
			ID:        "task-1",
			Title:     "Task One",
			Path:      "25 Tasks/Task One.md",
			Status:    "next",
			Phase:     "todo",
			TaskType:  "llm",
			ShortID:   "sh1",
			Assignee:  "alice",
			Goals:     []string{"[[Goal One]]"},
			Cluster:   &cluster,
			Flag:      true,
			Running:   true,
			UpdatedAt: &later,
			DeferDate: &now,
			Vault:     "v",
		}
		index := NewIndex(Config{
			VaultPath: "/tmp/v",
			VaultName: "v",
			TasksDir:  "25 Tasks",
		}, NewNoopMetrics())
		index.tasks = []TaskItem{item}
		index.taskByID = map[string]int{}
		index.taskSets = newTaskSets()
		registerTask(index.taskByID, index.taskSets, item, 0)

		filters := []TaskFilter{
			{},
			{Assignee: "alice"}, {Assignee: "bob"},
			{Vault: "v"}, {Vault: "x"},
			{Statuses: []string{"next"}}, {Statuses: []string{"done"}},
			{Phases: []string{"todo"}}, {Phases: []string{"execution"}},
			{Goal: "Goal One"}, {Goal: "Other"},
			{Cluster: "c1"}, {Cluster: "c2"},
			{TaskTypes: []string{"llm"}}, {TaskTypes: []string{"other"}},
			{TaskTypes: []string{""}},
			{ShortID: "sh1"}, {ShortID: "sh2"},
			{UpdatedSince: &now}, {UpdatedSince: &later}, {UpdatedSince: &future},
			{Flag: &flagTrue}, {Flag: &flagFalse},
			{Running: &flagTrue}, {Running: &flagFalse},
			{DueNow: true, Now: now}, {DueNow: true, Now: now.Add(-time.Hour)},
		}
		for _, filter := range filters {
			live := len(index.filterTasks(filter)) == 1
			archived := taskMatchesFilter(item, filter)
			Expect(archived).To(Equal(live), "filter %+v", filter)
		}
	})
})

var _ = Describe("Watch event batches", func() {
	newWatchIndex := func() (*Index, string) {
		vaultPath, err := os.MkdirTemp("", "vault-api-watch-batch")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Alpha.md"),
			[]byte("---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Beta.md"),
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"),
			0o600,
		)).To(Succeed())
		index := NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
		Expect(index.Build(context.Background(), storageForArchiveTest())).To(Succeed())
		return index, vaultPath
	}

	It("applies mixed live and archive events of one tick in one batch", func() {
		ctx := context.Background()
		index, vaultPath := newWatchIndex()
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Alpha.md"),
			[]byte("---\ntask_identifier: task-alpha\nstatus: completed\n---\n\nAlpha edited\n"),
			0o600,
		)).To(Succeed())
		Expect(os.Remove(filepath.Join(archiveDir, "Beta.md"))).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Gamma.md"),
			[]byte("---\ntask_identifier: task-gamma\nstatus: completed\n---\n\nGamma\n"),
			0o600,
		)).To(Succeed())
		index.mu.RLock()
		genBefore := index.archiveGeneration
		index.mu.RUnlock()

		rebuilt := false
		ok := handleChanges(
			ctx,
			index,
			storageForArchiveTest(),
			[]ops.WatchEvent{
				{Event: "modified", Type: "task", Name: "Alpha", Path: "25 Tasks/Alpha.md"},
				{
					Event: "deleted",
					Type:  "task",
					Name:  "Beta",
					Path:  "25 Tasks/archive/2026/12/01/Beta.md",
				},
				{
					Event: "created",
					Type:  "task",
					Name:  "Gamma",
					Path:  "25 Tasks/archive/2026/12/01/Gamma.md",
				},
			},
			make(chan ops.WatchEvent, 1),
			func() { rebuilt = true },
			nil,
		)
		Expect(ok).To(BeTrue())
		Expect(rebuilt).To(BeFalse())
		item, found, _ := index.GetTask("task-alpha")
		Expect(found).To(BeTrue())
		Expect(item.Status).To(Equal("completed"))
		_, betaFound := index.GetArchivedTask("task-beta")
		Expect(betaFound).To(BeFalse())
		_, gammaFound := index.GetArchivedTask("task-gamma")
		Expect(gammaFound).To(BeTrue())
		index.mu.RLock()
		Expect(index.archiveGeneration).To(Equal(genBefore + 1))
		index.mu.RUnlock()
	})

	It("applies archive delete and create in both orders", func() {
		ctx := context.Background()
		for _, order := range []string{"delete-create", "create-delete"} {
			index, vaultPath := newWatchIndex()
			archiveDir := filepath.Join(vaultPath, "25 Tasks", "archive", "2026", "12", "01")
			path := "25 Tasks/archive/2026/12/01/Beta.md"
			Expect(os.Remove(filepath.Join(archiveDir, "Beta.md"))).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(archiveDir, "Beta.md"),
				[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"),
				0o600,
			)).To(Succeed())
			deleted := ops.WatchEvent{Event: "deleted", Type: "task", Name: "Beta", Path: path}
			created := ops.WatchEvent{Event: "created", Type: "task", Name: "Beta", Path: path}
			events := []ops.WatchEvent{deleted, created}
			if order == "create-delete" {
				events = []ops.WatchEvent{created, deleted}
			}
			Expect(handleChanges(
				ctx, index, storageForArchiveTest(), events,
				make(chan ops.WatchEvent, 1), func() {}, nil,
			)).To(BeTrue())
			_, found := index.GetArchivedTask("task-beta")
			Expect(found).To(Equal(order == "delete-create"), order)
		}
	})

	It("forgets the page stat on a watch archive delete so a restored page is re-added", func() {
		ctx := context.Background()
		index, vaultPath := newWatchIndex()
		archiveDir := filepath.Join(vaultPath, "25 Tasks", "archive", "2026", "12", "01")
		beta := filepath.Join(archiveDir, "Beta.md")
		info, err := os.Stat(beta)
		Expect(err).To(BeNil())
		// Remember the stat through the attached/refresh path.
		Expect(ApplyPageChanges(ctx, index, storageForArchiveTest(), []PageChange{
			{Name: "Beta", Path: "25 Tasks/archive/2026/12/01/Beta.md"},
		})).To(BeTrue())

		Expect(os.Remove(beta)).To(Succeed())
		Expect(handleChanges(
			ctx,
			index,
			storageForArchiveTest(),
			[]ops.WatchEvent{
				{
					Event: "deleted",
					Type:  "task",
					Name:  "Beta",
					Path:  "25 Tasks/archive/2026/12/01/Beta.md",
				},
			},
			make(chan ops.WatchEvent, 1),
			func() {},
			nil,
		)).To(BeTrue())
		_, found := index.GetArchivedTask("task-beta")
		Expect(found).To(BeFalse())

		Expect(os.WriteFile(
			beta,
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"),
			0o600,
		)).To(Succeed())
		Expect(os.Chtimes(beta, info.ModTime(), info.ModTime())).To(Succeed())
		Expect(handleChanges(
			ctx,
			index,
			storageForArchiveTest(),
			[]ops.WatchEvent{
				{
					Event: "created",
					Type:  "task",
					Name:  "Beta",
					Path:  "25 Tasks/archive/2026/12/01/Beta.md",
				},
			},
			make(chan ops.WatchEvent, 1),
			func() {},
			nil,
		)).To(BeTrue())
		_, found = index.GetArchivedTask("task-beta")
		Expect(found).To(BeTrue())
	})

	It("falls back to the refresh and requests a rebuild when an archive read fails", func() {
		ctx := context.Background()
		index, vaultPath := newWatchIndex()
		archiveDir := filepath.Join(vaultPath, "25 Tasks", "archive", "2026", "12", "01")
		broken := filepath.Join(archiveDir, "Broken.md")
		Expect(os.WriteFile(
			broken,
			[]byte("---\ntask_identifier: task-broken\nstatus: completed\n---\n\nBroken\n"),
			0o600,
		)).To(Succeed())
		Expect(os.Chmod(broken, 0o000)).To(Succeed())
		DeferCleanup(func() { _ = os.Chmod(broken, 0o600) })
		rebuilt := false
		ok := handleChanges(
			ctx,
			index,
			storageForArchiveTest(),
			[]ops.WatchEvent{
				{
					Event: "created",
					Type:  "task",
					Name:  "Broken",
					Path:  "25 Tasks/archive/2026/12/01/Broken.md",
				},
			},
			make(chan ops.WatchEvent, 1),
			func() { rebuilt = true },
			nil,
		)
		Expect(ok).To(BeTrue())
		Expect(rebuilt).To(BeTrue())
	})
})
