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

var _ = Describe("snapshot export", func() {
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
		vaultPath, err = os.MkdirTemp("", "vault-api-snapshot-test")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		goalsDir = filepath.Join(vaultPath, "24 Goals")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())

		metrics = &testMetrics{reads: map[string]int64{}}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = vaultapi.NewCountingPageStorage(
			storage.NewPageStorage(storageConfig),
			metrics,
		)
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

	It("names the export failure in the readiness answer instead of only the log", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		initAndCommit(vaultPath, "seed")
		good := vaultapi.ResolveHead(vaultPath)
		Expect(good).NotTo(BeEmpty())

		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.Readiness().ExportError).To(BeEmpty())

		// The ref moves to a commit the repository does not carry — the shape the
		// 2026-12-12 outage logged 502 times, where the only trace of the failure
		// was a log line and every consumer read answered 503.
		writeHead(vaultPath, "00000000")
		Expect(index.Build(ctx, store)).To(Succeed())

		readiness := index.Readiness()
		Expect(readiness.ExportHead).To(Equal("00000000"))
		Expect(readiness.ExportError).NotTo(BeEmpty())
		Expect(readiness.ExportError).To(ContainSubstring("00000000"))
	})

	It("clears the export failure once a build exports again", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		initAndCommit(vaultPath, "seed")
		good := vaultapi.ResolveHead(vaultPath)
		Expect(good).NotTo(BeEmpty())

		writeHead(vaultPath, "00000000")
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.Readiness().ExportError).NotTo(BeEmpty())

		// A stale failure would keep reporting an outage the next build recovered
		// from, so the field answers "is the export failing now", not "did it ever".
		writeHead(vaultPath, good)
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.Readiness().ExportError).To(BeEmpty())
		Expect(index.Readiness().ExportHead).To(BeEmpty())
	})

	It(
		"publishes the live-tree build when the export fails deterministically and the tree moves",
		func() {
			// The commit tree carries no page directory while the live tree does, so the
			// export fails deterministically and every build reads the live working tree.
			// Abandoning such a build whenever HEAD moves leaves the index unadvancing —
			// the 2026-12-11/12 outage — so it publishes the live tree instead.
			Expect(os.WriteFile(filepath.Join(vaultPath, "ticker.txt"), []byte("seed\n"), 0o600)).
				To(Succeed())
			initAndCommit(vaultPath, "seed")
			writeFile(tasksDir, "Alpha", taskFrontmatter(
				"status: in_progress",
				"phase: execution",
				"task_identifier: 11111111-1111-1111-1111-111111111111",
			))

			moving := &headMovingStorage{
				PageStorage: store,
				vaultPath:   vaultPath,
				newHead:     "bbbbbbbb",
			}
			Expect(index.Build(ctx, moving)).To(Succeed())
			Expect(index.Built()).To(BeTrue())
			Expect(index.Readiness().ExportError).NotTo(BeEmpty())
			open, _, _ := index.QueryTasks(
				context.Background(),
				vaultapi.TaskFilter{Statuses: []string{"in_progress"}},
			)
			Expect(open).To(HaveLen(1))
			Expect(open[0].Title).To(Equal("Alpha"))
		},
	)

	It("names the vault on the export-failure warning token", func() {
		// The primary's /readiness carries only the primary's export_error, so an
		// attached vault's failed export is visible only on this line: it names the
		// vault whose build failed, not the primary.
		Expect(vaultapi.ExportFailureLine("seibert-personal")).
			To(Equal("vault=seibert-personal index build reads the live working tree"))
	})
})
