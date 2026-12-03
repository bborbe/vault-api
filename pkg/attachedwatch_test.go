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

var _ = Describe("Attached stat-diff watch", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		store     storage.PageStorage
		index     *vaultapi.Index
		cfg       vaultapi.Config
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-attached-test")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "23 Topics"), 0o700)).To(Succeed())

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
		index = vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("detects a changed page and applies it without a rebuild", func() {
		writeFile(tasksDir, "One", taskFrontmatter("status: in_progress"))
		Expect(index.Build(ctx, store)).To(Succeed())

		stamps, scanErr := vaultapi.ScanPageStamps(ctx, cfg)
		Expect(scanErr).To(BeNil())
		Expect(stamps).To(HaveKey("25 Tasks/One.md"))

		writeFile(tasksDir, "One", taskFrontmatter("status: in_progress", "priority: 4"))
		next, scanErr := vaultapi.ScanPageStamps(ctx, cfg)
		Expect(scanErr).To(BeNil())
		changed, removed := vaultapi.DiffPageStamps(stamps, next)
		Expect(changed).To(ConsistOf("25 Tasks/One.md"))
		Expect(removed).To(BeEmpty())

		vaultapi.ApplyPageStamps(ctx, index, store, cfg, changed, removed)

		all, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
		Expect(all).To(HaveLen(1))
		Expect(all[0].Priority).To(Equal(4))
	})

	It("detects a removed page and drops it from the index", func() {
		writeFile(tasksDir, "One", taskFrontmatter("status: in_progress"))
		Expect(index.Build(ctx, store)).To(Succeed())

		stamps, scanErr := vaultapi.ScanPageStamps(ctx, cfg)
		Expect(scanErr).To(BeNil())
		Expect(os.Remove(filepath.Join(tasksDir, "One.md"))).To(Succeed())
		next, scanErr := vaultapi.ScanPageStamps(ctx, cfg)
		Expect(scanErr).To(BeNil())
		changed, removed := vaultapi.DiffPageStamps(stamps, next)
		Expect(changed).To(BeEmpty())
		Expect(removed).To(ConsistOf("25 Tasks/One.md"))

		vaultapi.ApplyPageStamps(ctx, index, store, cfg, changed, removed)

		all, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
		Expect(all).To(BeEmpty())
	})
})
