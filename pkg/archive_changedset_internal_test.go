// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"os"
	"path/filepath"

	"github.com/bborbe/vault-cli/pkg/ops"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Archive changed-set mapping", func() {
	scoped := []string{"25 Tasks", "24 Goals", "23 Topics"}

	It("accepts an exact archive page under the tasks directory", func() {
		page, ok := pageFromPath(scoped, "25 Tasks", "25 Tasks/archive/2026/12/01/Gamma.md")
		Expect(ok).To(BeTrue())
		Expect(page).To(Equal(changedPage{
			dir:     "25 Tasks/archive/2026/12/01",
			name:    "Gamma",
			archive: true,
		}))
	})

	It("ignores stray, deeper and malformed archive paths", func() {
		for _, rel := range []string{
			"25 Tasks/archive/notes.md",
			"25 Tasks/archive/2026/12/01/deeper/x.md",
			"25 Tasks/archive/2026/1/01/Gamma.md",
			"25 Tasks/archive/2026/12/01/Gamma.txt",
		} {
			_, ok := pageFromPath(scoped, "25 Tasks", rel)
			Expect(ok).To(BeFalse(), "path %q", rel)
		}
	})

	It("keeps goals and topics one level deep", func() {
		_, ok := pageFromPath(scoped, "25 Tasks", "24 Goals/archive/2026/12/01/Gamma.md")
		Expect(ok).To(BeFalse())
		_, ok = pageFromPath(scoped, "25 Tasks", "23 Topics/archive/2026/12/01/Gamma.md")
		Expect(ok).To(BeFalse())
	})

	It("does not treat goals as the archive root when the tasks directory is empty", func() {
		_, ok := pageFromPath(
			[]string{"24 Goals", "23 Topics"},
			"",
			"24 Goals/archive/2026/12/01/Gamma.md",
		)
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("Archive watch events", func() {
	var (
		ctx       context.Context
		vaultPath string
		store     storage.PageStorage
		index     *Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-archive-watch")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		for _, dir := range []string{"25 Tasks", "24 Goals"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o700)).To(Succeed())
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = storage.NewPageStorage(storageConfig)
		index = NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
	})

	writeArchive := func(date, name, content string) string {
		dir := filepath.Join(vaultPath, "25 Tasks", "archive", filepath.FromSlash(date))
		Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
		full := filepath.Join(dir, name+".md")
		Expect(os.WriteFile(full, []byte(content), 0o600)).To(Succeed())
		return full
	}

	It("upserts an archived page from a watch event and removes it on delete", func() {
		writeArchive("2026/12/01", "Gamma",
			"---\ntask_identifier: task-gamma\nstatus: completed\n---\n\nBody\n")
		ev := ops.WatchEvent{
			Event: "created",
			Type:  "task",
			Name:  "Gamma",
			Path:  "25 Tasks/archive/2026/12/01/Gamma.md",
		}
		Expect(applyOneEvent(ctx, index, store, ev)).To(BeTrue())

		entry, found := index.GetArchivedTask("task-gamma")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Gamma.md"))
		Expect(entry.Status).To(Equal("completed"))
		items, _, _ := index.QueryTasks(context.Background(), TaskFilter{})
		Expect(items).To(BeEmpty())

		deleteEvent := ev
		deleteEvent.Event = "deleted"
		Expect(applyOneEvent(ctx, index, store, deleteEvent)).To(BeTrue())
		_, found = index.GetArchivedTask("task-gamma")
		Expect(found).To(BeFalse())
	})

	It("does not mark the archive ready from an incremental upsert after a failed scan", func() {
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "25 Tasks", "archive"), []byte("x"), 0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.ArchiveState()).To(Equal(ArchiveUnavailable))

		Expect(os.Remove(filepath.Join(vaultPath, "25 Tasks", "archive"))).To(Succeed())
		writeArchive("2026/12/01", "Gamma",
			"---\ntask_identifier: task-gamma\nstatus: completed\n---\n\nBody\n")
		ev := ops.WatchEvent{
			Event: "created",
			Type:  "task",
			Name:  "Gamma",
			Path:  "25 Tasks/archive/2026/12/01/Gamma.md",
		}
		Expect(applyOneEvent(ctx, index, store, ev)).To(BeTrue())
		Expect(index.ArchiveState()).To(Equal(ArchiveUnavailable),
			"an incremental upsert must not mark a failed archive scan ready")
		entry, found := index.GetArchivedTask("task-gamma")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Gamma.md"))

		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.ArchiveState()).To(Equal(ArchiveReady))
	})

	It("ignores a malformed nested path under the tasks directory", func() {
		writeArchive("2026/12/01", "Gamma",
			"---\ntask_identifier: task-gamma\nstatus: completed\n---\n")
		ev := ops.WatchEvent{
			Event: "created",
			Type:  "task",
			Name:  "Gamma",
			Path:  "25 Tasks/archive/2026/12/01/deeper/Gamma.md",
		}
		Expect(applyOneEvent(ctx, index, store, ev)).To(BeTrue())
		Expect(index.ArchivedEntries()).To(BeEmpty())
	})
})

var _ = Describe("Archive Snapshot validation", func() {
	var index *Index

	BeforeEach(func() {
		index = NewIndex(Config{
			VaultPath: "/tmp/vault",
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, NewNoopMetrics())
	})

	snapshot := func(body IndexSnapshotBody) *IndexSnapshot {
		return &IndexSnapshot{Body: body}
	}

	It("accepts a RefreshSeen entry in an exact archive date directory", func() {
		err := index.validateRestoredPages(context.Background(), snapshot(IndexSnapshotBody{
			RefreshSeen: []IndexSnapshotPage{
				{Dir: "25 Tasks/archive/2026/12/01", Name: "Gamma"},
			},
		}))
		Expect(err).NotTo(HaveOccurred())
	})

	It("rejects a RefreshSeen entry in a malformed archive directory", func() {
		for _, dir := range []string{
			"25 Tasks/archive/notes",
			"25 Tasks/archive/2026/12/01/deeper",
		} {
			err := index.validateRestoredPages(context.Background(), snapshot(IndexSnapshotBody{
				RefreshSeen: []IndexSnapshotPage{{Dir: dir, Name: "Gamma"}},
			}))
			Expect(err).To(HaveOccurred(), "dir %q", dir)
			Expect(IsSnapshotRejected(err)).To(BeTrue(), "dir %q", dir)
		}
	})

	It("rejects a snapshot archive entry outside the exact archive shape", func() {
		for _, entry := range []ArchiveEntry{
			{Path: "25 Tasks/archive/notes.md", Title: "notes"},
			{Path: "25 Tasks/archive/2026/12/01/deeper/Gamma.md", Title: "Gamma"},
			{Path: "25 Tasks/archive/2026/12/01/Gamma.md", Title: "bad/title"},
		} {
			err := index.validateRestoredPages(context.Background(), snapshot(IndexSnapshotBody{
				Archive: []ArchiveEntry{entry},
			}))
			Expect(err).To(HaveOccurred(), "entry %q", entry.Path)
			Expect(IsSnapshotRejected(err)).To(BeTrue(), "entry %q", entry.Path)
		}
	})
})
