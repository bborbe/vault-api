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
})
