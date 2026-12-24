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

var _ = Describe("typed objective and flag projections", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		goalsDir  string
		metrics   *testMetrics
		store     storage.PageStorage
		index     *vaultapi.Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-objectives-test")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		goalsDir = filepath.Join(vaultPath, "24 Goals")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())
		metrics = &testMetrics{reads: map[string]int64{}}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = vaultapi.NewCountingPageStorage(storage.NewPageStorage(storageConfig), metrics)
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

	It("projects the goal page's objective and objectives entries", func() {
		writeFile(
			goalsDir,
			"Single Objective",
			"---\npage_type: goal\nstatus: next\nobjective: '[[Find a Trading Strategy 2026Q4]]'\n---\n\nBody\n",
		)
		writeFile(
			goalsDir,
			"Block Objectives",
			"---\npage_type: goal\nstatus: next\nobjectives:\n    - '[[Restore Trading Profitability 2026Q2]]'\n    - '[[Second Objective]]'\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		single, found, _ := index.GetGoal("Single Objective")
		Expect(found).To(BeTrue())
		Expect(single.Objective).To(Equal([]string{"[[Find a Trading Strategy 2026Q4]]"}))
		Expect(single.Objectives).To(BeEmpty())

		block, found, _ := index.GetGoal("Block Objectives")
		Expect(found).To(BeTrue())
		Expect(
			block.Objectives,
		).To(Equal([]string{"[[Restore Trading Profitability 2026Q2]]", "[[Second Objective]]"}))
		Expect(block.Objective).To(BeEmpty())
	})

	It("reads FlagYAML as a strict YAML boolean, not GetBool", func() {
		writeFile(tasksDir, "Plain Flag",
			"---\nstatus: next\nphase: todo\nflag: true\nflag_set_by: operator\n---\n\nBody\n")
		writeFile(tasksDir, "Quoted Flag",
			"---\nstatus: next\nphase: todo\nflag: \"true\"\nflag_set_by: operator\n---\n\nBody\n")
		writeFile(tasksDir, "False Flag",
			"---\nstatus: next\nphase: todo\nflag: false\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())

		plain, found, _ := index.GetTask("Plain Flag")
		Expect(found).To(BeTrue())
		Expect(plain.Flag).To(BeTrue())
		Expect(plain.FlagYAML).To(BeTrue())

		quoted, found, _ := index.GetTask("Quoted Flag")
		Expect(found).To(BeTrue())
		Expect(quoted.Flag).To(BeTrue(), "GetBool accepts a quoted true")
		Expect(quoted.FlagYAML).To(BeFalse(), "strict YAML boolean refuses a quoted true")

		falseFlag, found, _ := index.GetTask("False Flag")
		Expect(found).To(BeTrue())
		Expect(falseFlag.FlagYAML).To(BeFalse())
	})

	It("projects an objective page's stated_share and approval fields", func() {
		objectiveDir := filepath.Join(vaultPath, "22 Objectives")
		Expect(os.MkdirAll(objectiveDir, 0o700)).To(Succeed())
		writeFile(
			objectiveDir,
			"Fix Basement Winter Water Ingress 2026Q4",
			"---\npage_type: objective\nstatus: completed\nstated_share: 10.0%\nflag: true\nflag_set_by: operator\n---\n\nBody\n",
		)
		pages, err := store.ListPages(ctx, vaultPath, "22 Objectives")
		Expect(err).To(BeNil())
		Expect(pages).To(HaveLen(1))
		item := vaultapi.ObjectiveItemFromPage(pages[0], vaultPath, "test")
		Expect(item.ID).To(Equal("fix-basement-winter-water-ingress-2026q4"))
		Expect(item.Title).To(Equal("Fix Basement Winter Water Ingress 2026Q4"))
		Expect(item.Path).To(Equal("22 Objectives/Fix Basement Winter Water Ingress 2026Q4.md"))
		Expect(item.Status).To(Equal("completed"))
		Expect(item.StatedShare).To(Equal("10.0%"))
		Expect(item.Flag).To(BeTrue())
		Expect(item.FlagYAML).To(BeTrue())
		Expect(item.FlagSetBy).To(Equal("operator"))
		Expect(item.Vault).To(Equal("test"))
	})
})
