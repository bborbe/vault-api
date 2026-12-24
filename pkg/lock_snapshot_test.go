// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"time"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("Lock snapshot identity", func() {
	const build = "v1.2.3+lock"

	var (
		ctx         context.Context
		vaultPath   string
		snapshotDir string
		store       storage.PageStorage
		cfgOn       vaultapi.Config
		cfgOff      vaultapi.Config
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-lock-snapshot")
		Expect(err).To(BeNil())
		snapshotDir, err = os.MkdirTemp("", "vault-api-lock-snapshot-dir")
		Expect(err).To(BeNil())
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"task_identifier: task-alpha",
			"status: in_progress",
			"phase: execution",
			"lock_cluster: nukeprod",
			"lock_job: job-1",
			"lock_id: lock-alpha",
			"lock_valid_until: 2026-12-24T12:05:00Z",
			"lock_keys:\n    - task/task-alpha",
		))
		initGitRepo(vaultPath)
		commitAll(vaultPath, "seed")

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = storage.NewPageStorage(storageConfig)

		cfgOn = vaultapi.Config{
			VaultPath:   vaultPath,
			VaultName:   "test",
			TasksDir:    "25 Tasks",
			GoalsDir:    "24 Goals",
			LockEnabled: true,
		}
		cfgOff = cfgOn
		cfgOff.LockEnabled = false
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
		Expect(os.RemoveAll(snapshotDir)).To(Succeed())
	})

	exportedSnapshot := func() *vaultapi.IndexSnapshot {
		index := vaultapi.NewIndex(cfgOn, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		snap, _, ok := index.ExportSnapshot(build, time.Now())
		Expect(ok).To(BeTrue())
		Expect(snap.Header.LockEnabled).To(BeTrue())
		return snap
	}

	It("rejects a snapshot written with the flag on by an index with it off", func() {
		snap := exportedSnapshot()
		index := vaultapi.NewIndex(cfgOff, vaultapi.NewNoopMetrics())

		err := index.ValidateSnapshotHeader(ctx, snap.Header, build)
		Expect(err).NotTo(BeNil())
		Expect(vaultapi.IsSnapshotRejected(err)).To(BeTrue())
		Expect(stderrors.Is(err, vaultapi.ErrSnapshotRejected)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("lock"))
	})

	It("rejects a snapshot written with the flag off by an index with it on", func() {
		offIndex := vaultapi.NewIndex(cfgOff, vaultapi.NewNoopMetrics())
		Expect(offIndex.Build(ctx, store)).To(Succeed())
		snap, _, ok := offIndex.ExportSnapshot(build, time.Now())
		Expect(ok).To(BeTrue())
		Expect(snap.Header.LockEnabled).To(BeFalse())

		onIndex := vaultapi.NewIndex(cfgOn, vaultapi.NewNoopMetrics())
		err := onIndex.ValidateSnapshotHeader(ctx, snap.Header, build)
		Expect(err).NotTo(BeNil())
		Expect(vaultapi.IsSnapshotRejected(err)).To(BeTrue())
		Expect(stderrors.Is(err, vaultapi.ErrSnapshotRejected)).To(BeTrue())
	})

	It("accepts a snapshot whose lock setting matches", func() {
		snap := exportedSnapshot()
		index := vaultapi.NewIndex(cfgOn, vaultapi.NewNoopMetrics())

		Expect(index.ValidateSnapshotHeader(ctx, snap.Header, build)).To(Succeed())
	})

	It("persists the lock setting through the file snapshot store", func() {
		snap := exportedSnapshot()
		snapshots := vaultapi.NewFileIndexSnapshotStore(snapshotDir, cfgOn.VaultName)
		Expect(snapshots.Save(ctx, snap)).To(Succeed())

		offIndex := vaultapi.NewIndex(cfgOff, vaultapi.NewNoopMetrics())
		loaded, err := snapshots.Load(ctx, offIndex, build)
		Expect(loaded).To(BeNil())
		Expect(err).NotTo(BeNil())
		Expect(vaultapi.IsSnapshotRejected(err)).To(BeTrue())
		Expect(stderrors.Is(err, vaultapi.ErrSnapshotRejected)).To(BeTrue())

		onIndex := vaultapi.NewIndex(cfgOn, vaultapi.NewNoopMetrics())
		loaded, err = snapshots.Load(ctx, onIndex, build)
		Expect(err).To(BeNil())
		Expect(loaded).NotTo(BeNil())
		Expect(loaded.Header.LockEnabled).To(BeTrue())
		Expect(loaded.Body.Tasks).To(HaveLen(1))
	})
})
