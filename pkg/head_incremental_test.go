// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"os"
	"path/filepath"
	"sort"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// The head-gated refresh loop applies a page diff instead of rebuilding, so the
// one thing that must hold is that the incremental result is the same index a
// full rebuild would have produced. A change-scoped path that silently drops a
// page is worse than the full rebuild it replaces: the page is gone from the
// board and nothing rebuilds it until the backstop interval.
var _ = Describe("Head-gated incremental refresh", func() {
	var (
		ctx   context.Context
		root  string
		cfg   vaultapi.Config
		index *vaultapi.Index
		store storage.PageStorage
	)

	taskTitles := func(idx *vaultapi.Index) []string {
		items, _, _ := idx.QueryTasks(vaultapi.TaskFilter{})
		titles := make([]string, 0, len(items))
		for _, item := range items {
			titles = append(titles, item.Title)
		}
		sort.Strings(titles)
		return titles
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		root, err = os.MkdirTemp("", "vault-api-head-incremental")
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{"tasks", "goals", "topics"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		cfg = vaultapi.Config{
			VaultPath: root, VaultName: "head",
			TasksDir: "tasks", GoalsDir: "goals", TopicsDir: "topics",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "tasks", "goals", "topics"
		store = storage.NewPageStorage(storageConfig)
		index = vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
	})

	AfterEach(func() { _ = os.RemoveAll(root) })

	It("matches a full rebuild after an add, a rename, a delete and an edit", func() {
		tasksDir := filepath.Join(root, "tasks")
		writeFile(tasksDir, "Keep", taskFrontmatter("title: Keep", "status: in_progress"))
		writeFile(tasksDir, "Rename Me", taskFrontmatter("title: Rename Me", "status: next"))
		writeFile(tasksDir, "Delete Me", taskFrontmatter("title: Delete Me", "status: next"))

		Expect(index.Build(ctx, store)).To(Succeed())
		state, err := vaultapi.ScanPageState(cfg)
		Expect(err).NotTo(HaveOccurred())

		// One of each change kind, which is where a page-diff path loses rows: a
		// rename is a delete and an add that share a title, so a differ keyed on the
		// path must remove the old one rather than leave both indexed.
		writeFile(tasksDir, "Added", taskFrontmatter("title: Added", "status: next"))
		writeFile(tasksDir, "Renamed", taskFrontmatter("title: Renamed", "status: in_progress"))
		Expect(os.Remove(filepath.Join(tasksDir, "Rename Me.md"))).To(Succeed())
		Expect(os.Remove(filepath.Join(tasksDir, "Delete Me.md"))).To(Succeed())
		writeFile(tasksDir, "Keep", taskFrontmatter("title: Keep", "status: done"))

		next, err := vaultapi.ScanPageState(cfg)
		Expect(err).NotTo(HaveOccurred())
		for _, change := range vaultapi.DiffPageState(state, next) {
			Expect(vaultapi.ApplyPageChange(ctx, index, store, change)).To(BeTrue())
		}
		index.AdoptHead("incremental-head")

		full := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(full.Build(ctx, store)).To(Succeed())

		Expect(taskTitles(index)).To(Equal(taskTitles(full)))
		Expect(taskTitles(index)).To(Equal([]string{"Added", "Keep", "Renamed"}))
		// The head must advance with the diff, or the refresh loop's
		// `index.Head() != current` gate stays true and re-scans every tick.
		Expect(index.Head()).To(Equal("incremental-head"))
	})
})
