// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("Lock projection", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		store     storage.PageStorage
	)

	newIndex := func(lockEnabled bool) *vaultapi.Index {
		return vaultapi.NewIndex(vaultapi.Config{
			VaultPath:   vaultPath,
			VaultName:   "test",
			TasksDir:    "25 Tasks",
			GoalsDir:    "24 Goals",
			LockEnabled: lockEnabled,
		}, vaultapi.NewNoopMetrics())
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-lock-projection")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = storage.NewPageStorage(storageConfig)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	Context("task row projection", func() {
		BeforeEach(func() {
			writeFile(tasksDir, "Alpha", taskFrontmatter(
				"task_identifier: task-alpha",
				"status: in_progress",
				"phase: execution",
				"lock_cluster: nukeprod",
				"lock_job: job-1",
				"lock_id: lock-alpha",
				"lock_valid_until: 2026-12-24T12:05:00Z",
				"lock_keys:\n    - task/task-alpha\n    - repo/Seibert-Data/agent",
			))
		})

		It("projects the five lock fields when enabled", func() {
			index := newIndex(true)
			Expect(index.Build(ctx, store)).To(Succeed())

			items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
			Expect(items).To(HaveLen(1))
			Expect(items[0].LockCluster).To(Equal("nukeprod"))
			Expect(items[0].LockJob).To(Equal("job-1"))
			Expect(items[0].LockID).To(Equal("lock-alpha"))
			Expect(items[0].LockValidUntil).To(Equal("2026-12-24T12:05:00Z"))
			Expect(items[0].LockKeys).To(Equal([]string{
				"task/task-alpha", "repo/Seibert-Data/agent",
			}))

			task, found, _ := index.GetTask("task-alpha")
			Expect(found).To(BeTrue())
			Expect(task.LockID).To(Equal("lock-alpha"))
			Expect(task.LockKeys).To(Equal([]string{
				"task/task-alpha", "repo/Seibert-Data/agent",
			}))
		})

		It("projects nothing and emits no lock_ key when disabled", func() {
			index := newIndex(false)
			Expect(index.Build(ctx, store)).To(Succeed())

			items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
			Expect(items).To(HaveLen(1))
			Expect(items[0].LockCluster).To(BeEmpty())
			Expect(items[0].LockJob).To(BeEmpty())
			Expect(items[0].LockID).To(BeEmpty())
			Expect(items[0].LockValidUntil).To(BeEmpty())
			Expect(items[0].LockKeys).To(BeNil())

			encoded, err := json.Marshal(items[0])
			Expect(err).To(BeNil())
			Expect(string(encoded)).NotTo(ContainSubstring(`"lock_`))
		})
	})

	Context("live lock list", func() {
		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

		BeforeEach(func() {
			writeFile(tasksDir, "Ended", taskFrontmatter(
				"task_identifier: ended",
				"status: in_progress",
				"lock_cluster: nukeprod",
				"lock_job: job-ended",
				"lock_id: lock-ended",
				"lock_valid_until: 2026-12-24T11:55:00Z",
			))
			writeFile(tasksDir, "Future", taskFrontmatter(
				"task_identifier: future",
				"status: in_progress",
				"lock_cluster: nukeprod",
				"lock_job: job-future",
				"lock_id: lock-future",
				"lock_valid_until: 2026-12-24T12:05:00Z",
				"lock_keys:\n    - task/future",
			))
			writeFile(tasksDir, "InsideMargin", taskFrontmatter(
				"task_identifier: inside-margin",
				"status: in_progress",
				"lock_cluster: nukeprod",
				"lock_job: job-margin",
				"lock_id: lock-margin",
				"lock_valid_until: 2026-12-24T11:59:00Z",
			))
			writeFile(tasksDir, "NoExpiry", taskFrontmatter(
				"task_identifier: no-expiry",
				"status: in_progress",
				"lock_cluster: nukeprod",
				"lock_job: job-no-expiry",
				"lock_id: lock-no-expiry",
			))
			writeFile(tasksDir, "BadExpiry", taskFrontmatter(
				"task_identifier: bad-expiry",
				"status: in_progress",
				"lock_cluster: nukeprod",
				"lock_job: job-bad-expiry",
				"lock_id: lock-bad-expiry",
				"lock_valid_until: not-a-time",
			))
			writeFile(tasksDir, "Unlocked", taskFrontmatter(
				"task_identifier: unlocked",
				"status: in_progress",
			))
		})

		It("lists only live rows sorted by path with non-nil keys", func() {
			index := newIndex(true)
			Expect(index.Build(ctx, store)).To(Succeed())

			locks := index.LiveLocks(now)
			Expect(locks).To(HaveLen(4))

			paths := make([]string, 0, len(locks))
			for _, lock := range locks {
				paths = append(paths, lock.Path)
				Expect(lock.LockKeys).NotTo(BeNil())
			}
			Expect(paths).To(Equal([]string{
				"25 Tasks/BadExpiry.md",
				"25 Tasks/Future.md",
				"25 Tasks/InsideMargin.md",
				"25 Tasks/NoExpiry.md",
			}))

			byPath := map[string]vaultapi.LockItem{}
			for _, lock := range locks {
				byPath[lock.Path] = lock
			}
			Expect(byPath["25 Tasks/Future.md"].TaskID).To(Equal("future"))
			Expect(byPath["25 Tasks/Future.md"].Title).To(Equal("Future"))
			Expect(byPath["25 Tasks/Future.md"].LockCluster).To(Equal("nukeprod"))
			Expect(byPath["25 Tasks/Future.md"].LockJob).To(Equal("job-future"))
			Expect(byPath["25 Tasks/Future.md"].LockID).To(Equal("lock-future"))
			Expect(byPath["25 Tasks/Future.md"].LockValidUntil).
				To(Equal("2026-12-24T12:05:00Z"))
			Expect(byPath["25 Tasks/Future.md"].LockKeys).To(Equal([]string{"task/future"}))
			Expect(byPath["25 Tasks/BadExpiry.md"].LockID).To(Equal("lock-bad-expiry"))
			Expect(byPath["25 Tasks/NoExpiry.md"].LockID).To(Equal("lock-no-expiry"))

			encoded, err := json.Marshal(byPath["25 Tasks/NoExpiry.md"])
			Expect(err).To(BeNil())
			Expect(string(encoded)).To(ContainSubstring(`"lock_keys":[]`))
		})

		It("returns an empty non-nil list when the feature is disabled", func() {
			index := newIndex(false)
			Expect(index.Build(ctx, store)).To(Succeed())

			locks := index.LiveLocks(now)
			Expect(locks).NotTo(BeNil())
			Expect(locks).To(BeEmpty())
		})

		It(
			"never lists an archived page carrying lock fields and never resolves it as a live row",
			func() {
				writeFile(tasksDir, "LiveLocked", taskFrontmatter(
					"task_identifier: live-locked",
					"status: in_progress",
					"lock_cluster: nukeprod",
					"lock_job: job-live",
					"lock_id: lock-live",
					"lock_valid_until: 2026-12-24T12:05:00Z",
					"lock_keys:\n    - task/live-locked",
				))
				archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
				Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
				writeFile(archiveDir, "ArchivedLocked", taskFrontmatter(
					"task_identifier: archived-locked",
					"status: in_progress",
					"lock_cluster: nukeprod",
					"lock_job: job-archived",
					"lock_id: lock-archived",
					"lock_valid_until: 2026-12-24T12:05:00Z",
					"lock_keys:\n    - task/archived-locked",
				))

				index := newIndex(true)
				Expect(index.Build(ctx, store)).To(Succeed())

				locks := index.LiveLocks(now)
				paths := make([]string, 0, len(locks))
				lockIDs := make([]string, 0, len(locks))
				for _, lock := range locks {
					paths = append(paths, lock.Path)
					lockIDs = append(lockIDs, lock.LockID)
				}
				Expect(paths).To(ContainElement("25 Tasks/LiveLocked.md"))
				Expect(paths).NotTo(ContainElement("25 Tasks/archive/2026/12/01/ArchivedLocked.md"))
				Expect(lockIDs).To(ContainElement("lock-live"))
				Expect(lockIDs).NotTo(ContainElement("lock-archived"))

				_, found, _ := index.GetTask("archived-locked")
				Expect(found).To(BeFalse())
			},
		)
	})

	Context("degraded page", func() {
		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		degradedContent := "---\n" +
			"task_identifier: degraded-1\n" +
			"status: in_progress\n" +
			"phase: execution\n" +
			"lock_cluster: nukeprod\n" +
			"lock_job: job-degraded\n" +
			"lock_id: lock-degraded\n" +
			"lock_valid_until: 2026-12-24T12:05:00Z\n" +
			"lock_keys:\n" +
			"    - task/degraded-1\n" +
			"    - repo/Seibert-Data/agent\n" +
			"foo: [\n" +
			"---\n\nBody\n"

		BeforeEach(func() {
			Expect(os.WriteFile(
				filepath.Join(tasksDir, "Degraded.md"),
				[]byte(degradedContent),
				0o600,
			)).To(Succeed())
		})

		It("lists a degraded page with scanned lock fields when enabled", func() {
			index := newIndex(true)
			Expect(index.Build(ctx, store)).To(Succeed())

			locks := index.LiveLocks(now)
			Expect(locks).To(HaveLen(1))
			Expect(locks[0].Path).To(Equal("25 Tasks/Degraded.md"))
			Expect(locks[0].LockCluster).To(Equal("nukeprod"))
			Expect(locks[0].LockJob).To(Equal("job-degraded"))
			Expect(locks[0].LockID).To(Equal("lock-degraded"))
			Expect(locks[0].LockValidUntil).To(Equal("2026-12-24T12:05:00Z"))
			Expect(locks[0].LockKeys).To(Equal([]string{
				"task/degraded-1", "repo/Seibert-Data/agent",
			}))
		})

		It("carries no lock fields and lists nothing when disabled", func() {
			index := newIndex(false)
			Expect(index.Build(ctx, store)).To(Succeed())

			items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
			Expect(items).To(HaveLen(1))
			Expect(items[0].Degraded).To(BeTrue())
			Expect(items[0].LockCluster).To(BeEmpty())
			Expect(items[0].LockJob).To(BeEmpty())
			Expect(items[0].LockID).To(BeEmpty())
			Expect(items[0].LockValidUntil).To(BeEmpty())
			Expect(items[0].LockKeys).To(BeNil())
			Expect(index.LiveLocks(now)).To(BeEmpty())
		})
	})

	Context("last confirmed", func() {
		BeforeEach(func() {
			writeFile(tasksDir, "Alpha", taskFrontmatter(
				"task_identifier: task-alpha",
				"status: in_progress",
			))
		})

		It("is non-zero after Build and advances on Verify", func() {
			index := newIndex(false)
			Expect(index.LastConfirmed().IsZero()).To(BeTrue())

			Expect(index.Build(ctx, store)).To(Succeed())
			before := index.LastConfirmed()
			Expect(before.IsZero()).To(BeFalse())

			index.Verify()
			Expect(index.LastConfirmed()).To(BeTemporally(">", before))
			Expect(strings.TrimSpace(index.LastConfirmed().UTC().Format(time.RFC3339))).
				NotTo(BeEmpty())
		})
	})
})
