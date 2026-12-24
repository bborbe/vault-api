// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("rebuildStaleIndexes", func() {
	const (
		olderBuild = "v1.0.0+a"
		build      = "v1.0.1+b"
	)

	var (
		ctx    context.Context
		cancel context.CancelFunc
		store  storage.PageStorage
	)

	// upgradedVault is an index that warmed from the snapshot an older build wrote.
	upgradedVault := func(name string) attachedVault {
		root := GinkgoT().TempDir()
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(root, dir, "page.md"),
				[]byte("---\nstatus: next\nphase: todo\n---\n\nBody\n"), 0o600,
			)).To(Succeed())
		}
		for _, args := range [][]string{
			{"init", "-q"},
			{"add", "."},
			{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "seed"},
		} {
			out, err := exec.Command("git", append([]string{"-C", root}, args...)...).
				CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: name, TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		older := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(older.Build(ctx, store)).To(Succeed())
		snap, _, ok := older.ExportSnapshot(olderBuild, time.Now())
		Expect(ok).To(BeTrue())
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		_, err := index.WarmStart(ctx, store, snap, build)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.StaleBuild()).To(Equal(olderBuild))
		return attachedVault{index: index, store: store, cfg: cfg}
	}

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store = storage.NewPageStorage(storageConfig)
	})

	AfterEach(func() {
		cancel()
	})

	It("waits for every attached vault, rebuilds all, and keeps running", func() {
		primary, first, second := upgradedVault("p"), upgradedVault("a"), upgradedVault("b")
		warmed := make(chan struct{}, 2)
		done := make(chan error, 1)
		go func() {
			done <- rebuildStaleIndexes(
				primary.index, store, []attachedVault{first, second}, warmed, time.Millisecond,
			)(ctx)
		}()

		warmed <- struct{}{}
		Consistently(primary.index.StaleBuild, 100*time.Millisecond).Should(Equal(olderBuild))

		warmed <- struct{}{}
		for _, vault := range []attachedVault{primary, first, second} {
			Eventually(vault.index.StaleBuild, 10*time.Second).Should(BeEmpty())
		}
		// The first runner to return stops the process.
		Consistently(done, 100*time.Millisecond).ShouldNot(Receive())
		cancel()
		Eventually(done, time.Second).Should(Receive(BeNil()))
	})

	It("retries a rebuild that failed", func() {
		vault := upgradedVault("a")
		hidden := vault.cfg.VaultPath + "-hidden"
		Expect(os.Rename(vault.cfg.VaultPath, hidden)).To(Succeed())
		go func() {
			_ = rebuildStaleIndexes(vault.index, store, nil, nil, 10*time.Millisecond)(ctx)
		}()
		Consistently(vault.index.StaleBuild, 200*time.Millisecond).Should(Equal(olderBuild))

		Expect(os.Rename(hidden, vault.cfg.VaultPath)).To(Succeed())

		Eventually(vault.index.StaleBuild, 10*time.Second).Should(BeEmpty())
	})
})
