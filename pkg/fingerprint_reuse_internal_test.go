// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs live in the internal package so they can count the page-directory
// walks through the bulkScanDir seam; they run under the external suite's RunSpecs.
var _ = Describe("fingerprint reuse", func() {
	It(
		"returns the walked fingerprint from the idle check and reuses it in RefreshChangedWithFingerprint",
		func() {
			ctx := context.Background()
			root := GinkgoT().TempDir()
			for _, dir := range []string{"T", "G", "P"} {
				Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
			}
			git := func(args ...string) {
				cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
				cmd.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
					"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
				)
				out, err := cmd.CombinedOutput()
				Expect(err).NotTo(HaveOccurred(), string(out))
			}
			git("init", "-q")
			writePage := func(name, content string) {
				Expect(
					os.WriteFile(filepath.Join(root, "T", name), []byte(content), 0o600),
				).To(Succeed())
			}
			writePage("A.md", "---\ntitle: A\nstatus: next\n---\n")
			git("add", "-A")
			git("commit", "-q", "-m", "base")

			cfg := Config{
				VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
			}
			storageConfig := storage.DefaultConfig()
			storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
			store := storage.NewPageStorage(storageConfig)
			index := NewIndex(cfg, NewNoopMetrics())
			Expect(index.Build(ctx, store)).To(Succeed())
			_, _, err := index.RefreshChanged(ctx, store)
			Expect(err).NotTo(HaveOccurred())

			// A page edit moves the fingerprint: the idle check is not idle and returns
			// the fingerprint it walked (one bulk scan per page directory).
			writePage("A.md", "---\ntitle: A\nstatus: completed\n---\n")
			expected := PageFingerprint(ctx, cfg)
			original := bulkScanDir
			scans := 0
			bulkScanDir = func(ctx context.Context, dir string) ([]fingerprintEntry, error) {
				scans++
				return original(ctx, dir)
			}
			DeferCleanup(func() { bulkScanDir = original })

			idle, fp, fpSet, err := index.IdleContextFingerprint(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(idle).To(BeFalse())
			Expect(fpSet).To(BeTrue())
			Expect(fp).To(Equal(expected))
			Expect(scans).To(Equal(3))
			Expect(index.IdleWith(fp)).To(BeFalse())

			// The diff reuses that fingerprint: no second walk in the same tick, and the
			// applied fingerprint it records is the one the caller walked.
			changed, parsed, err := index.RefreshChangedWithFingerprint(ctx, store, fp, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(Equal(1))
			Expect(parsed).To(Equal(1))
			Expect(scans).To(Equal(3))
			Expect(index.IdleWith(fp)).To(BeTrue())

			// Without a caller fingerprint it walks itself.
			writePage("A.md", "---\ntitle: A\nstatus: next\n---\n")
			changed, parsed, err = index.RefreshChangedWithFingerprint(
				ctx,
				store,
				Fingerprint{},
				false,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(Equal(1))
			Expect(parsed).To(Equal(1))
			Expect(scans).To(Equal(6))
		},
	)

	It(
		"RefreshChangedNoFingerprint applies the diff without walking or recording a fingerprint",
		func() {
			ctx := context.Background()
			root := GinkgoT().TempDir()
			for _, dir := range []string{"T", "G", "P"} {
				Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
			}
			git := func(args ...string) {
				cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
				cmd.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
					"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
				)
				out, err := cmd.CombinedOutput()
				Expect(err).NotTo(HaveOccurred(), string(out))
			}
			git("init", "-q")
			writePage := func(name, content string) {
				Expect(
					os.WriteFile(filepath.Join(root, "T", name), []byte(content), 0o600),
				).To(Succeed())
			}
			writePage("A.md", "---\ntitle: A\nstatus: next\n---\n")
			git("add", "-A")
			git("commit", "-q", "-m", "base")

			cfg := Config{
				VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
			}
			storageConfig := storage.DefaultConfig()
			storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
			store := storage.NewPageStorage(storageConfig)
			index := NewIndex(cfg, NewNoopMetrics())
			Expect(index.Build(ctx, store)).To(Succeed())

			// An in-place edit of the same page: no create/rename, the directory
			// mtime does not move.
			dirBefore, err := os.Stat(filepath.Join(root, "T"))
			Expect(err).NotTo(HaveOccurred())
			writePage("A.md", "---\ntitle: A\nstatus: completed\n---\n")
			dirAfter, err := os.Stat(filepath.Join(root, "T"))
			Expect(err).NotTo(HaveOccurred())
			Expect(dirAfter.ModTime()).To(Equal(dirBefore.ModTime()))

			original := bulkScanDir
			scans := 0
			bulkScanDir = func(ctx context.Context, dir string) ([]fingerprintEntry, error) {
				scans++
				return original(ctx, dir)
			}
			DeferCleanup(func() { bulkScanDir = original })

			changed, parsed, err := index.RefreshChangedNoFingerprint(ctx, store)
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(Equal(1))
			Expect(parsed).To(Equal(1))
			// No page directory was walked, and no fingerprint was recorded, so the
			// idle check cannot claim the tree matches the index.
			Expect(scans).To(Equal(0))
			Expect(index.Idle(ctx)).To(BeFalse())

			items, _, _ := index.QueryTasks(context.Background(), TaskFilter{})
			Expect(items).To(HaveLen(1))
			Expect(items[0].Status).To(Equal("completed"))
		},
	)
})
