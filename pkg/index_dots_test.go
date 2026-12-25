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

var _ = Describe("Index task body with an ellipsis in the page name", func() {
	It("builds a vault whose task page name contains dots", func() {
		ctx := context.Background()
		vaultPath := GinkgoT().TempDir()
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		name := "Verify go test .-pkg-... on head"
		writeFile(
			tasksDir,
			name,
			taskFrontmatter("status: next", "phase: todo")+
				"\n# Progress\n\n- [x] one\n- [ ] two\n",
		)
		initGitRepo(vaultPath)
		commitAll(vaultPath, "seed")

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, storage.NewPageStorage(storageConfig))).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(0))
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal(name))
		Expect(items[0].Met).To(Equal("1/2"))
		Expect(items[0].ProgressHash).NotTo(BeEmpty())
	})
})
