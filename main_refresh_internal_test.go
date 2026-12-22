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

// The deployed periodic tick must apply the changed set on every tick, not only when
// HEAD has moved. A writer edits the working tree long before anything commits it, so
// a HEAD gate leaves the index one commit behind — the same defect the watch path's
// refresh was already fixed for. This spec fails if the gate is restored: the tick
// returns early, and the row keeps the committed status.
var _ = Describe("rebuildOrVerify", func() {
	var (
		ctx       context.Context
		vaultPath string
		store     storage.PageStorage
		index     *vaultapi.Index
	)

	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = vaultPath
		cmd.Env = append(
			os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
	}

	writeTask := func(status string) {
		body := "---\n" +
			"task_identifier: 11111111-1111-1111-1111-111111111111\n" +
			"status: " + status + "\n" +
			"---\n\n# Impact\n\ntest page\n"
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "25 Tasks", "A Task.md"), []byte(body), 0o644,
		)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-tick")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		for _, dir := range []string{"25 Tasks", "24 Goals", "23 Topics"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o755)).To(Succeed())
		}
		git("init", "-q")
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store = storage.NewPageStorage(storageConfig)
		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, vaultapi.NewNoopMetrics())
	})

	It("applies a working-tree change although HEAD has not moved", func() {
		writeTask("next")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		Expect(index.Build(ctx, store)).To(Succeed())

		writeTask("completed") // working tree only; nothing is committed

		lastRebuild := time.Now()
		lastDiff := time.Time{}
		rebuildOrVerify(
			ctx,
			index,
			store,
			&lastRebuild,
			&lastDiff,
			0,
		)

		item, ok, invalid := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(invalid).To(BeEmpty())
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("completed"))
	})

	// A page edit made in place (same path, same directory) leaves the page
	// directory's mtime unchanged, so a directory-mtime skip would never see it.
	// The tick runs the changed-set diff directly and applies it on the next tick.
	It("applies an in-place edit that leaves the page directory mtime unchanged", func() {
		writeTask("next")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		Expect(index.Build(ctx, store)).To(Succeed())

		dirBefore, err := os.Stat(filepath.Join(vaultPath, "25 Tasks"))
		Expect(err).NotTo(HaveOccurred())
		writeTask("completed") // in place: the directory mtime does not move
		dirAfter, err := os.Stat(filepath.Join(vaultPath, "25 Tasks"))
		Expect(err).NotTo(HaveOccurred())
		Expect(dirAfter.ModTime()).To(Equal(dirBefore.ModTime()))

		lastRebuild := time.Now()
		lastDiff := time.Time{}
		rebuildOrVerify(ctx, index, store, &lastRebuild, &lastDiff, 0)

		item, ok, invalid := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(invalid).To(BeEmpty())
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("completed"))
	})

	// The changed-set refresh spawns two git subprocesses over the page dirs, so it
	// runs at most once per CHANGEDSET_MIN_INTERVAL. Inside that bound the index is
	// left as it is — the change is picked up on the next run, not lost.
	It("defers the changed-set diff while inside the min interval", func() {
		writeTask("next")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		Expect(index.Build(ctx, store)).To(Succeed())

		writeTask("completed") // working tree only; nothing is committed

		lastRebuild := time.Now()
		lastDiff := time.Now()
		rebuildOrVerify(
			ctx,
			index,
			store,
			&lastRebuild,
			&lastDiff,
			time.Hour,
		)

		item, ok, invalid := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(invalid).To(BeEmpty())
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("next"))
	})

	// A HEAD-only move (an empty commit, the git-ai-sync shape where HEAD moves
	// while the tree it committed is already indexed) no longer takes a
	// fingerprint-gated skip: the tick runs the changed-set diff, applies
	// nothing, and advances the indexed head to the new commit.
	It("advances the indexed head on a HEAD-only move without re-reading pages", func() {
		writeTask("next")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		Expect(index.Build(ctx, store)).To(Succeed())

		lastRebuild := time.Now()
		lastDiff := time.Time{}
		rebuildOrVerify(
			ctx,
			index,
			store,
			&lastRebuild,
			&lastDiff,
			0,
		)
		indexedBefore := index.IndexedHead()
		Expect(indexedBefore).NotTo(BeEmpty())

		// A git-ai-sync-style commit: HEAD moves, the page directories do not.
		git("commit", "-q", "--allow-empty", "-m", "head move")
		headAfter := vaultapi.ResolveHead(vaultPath)
		Expect(headAfter).NotTo(Equal(indexedBefore))

		lastDiff = time.Time{}
		rebuildOrVerify(ctx, index, store, &lastRebuild, &lastDiff, 0)

		Expect(index.IndexedHead()).To(Equal(headAfter))
		item, ok, invalid := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(invalid).To(BeEmpty())
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("next"))
	})

	// The complement: a changed working tree is applied on the next tick.
	It("refreshes when the working tree changed", func() {
		writeTask("next")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		Expect(index.Build(ctx, store)).To(Succeed())

		lastRebuild := time.Now()
		lastDiff := time.Time{}
		rebuildOrVerify(
			ctx,
			index,
			store,
			&lastRebuild,
			&lastDiff,
			0,
		)

		writeTask("completed")

		lastDiff = time.Time{}
		rebuildOrVerify(
			ctx,
			index,
			store,
			&lastRebuild,
			&lastDiff,
			0,
		)

		item, ok, invalid := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(invalid).To(BeEmpty())
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("completed"))
	})
})

// The link index walk is stat-only but costs one os.Lstat per page, so its cadence
// is bounded rather than run on every refresh tick. The cadence must be the
// configured interval when one is set, and must fall back to the refresh interval
// when it is unset — a zero handed to time.NewTicker panics, and a zero that fell
// back to "walk every other tick" is the bug this replaces.
var _ = Describe("linkRefreshCadence", func() {
	It("returns the configured interval when one is set", func() {
		Expect(linkRefreshCadence(60*time.Second, 2*time.Second)).To(Equal(60 * time.Second))
	})

	It("falls back to the refresh interval when the configured value is zero", func() {
		Expect(linkRefreshCadence(0, 2*time.Second)).To(Equal(2 * time.Second))
	})

	It("falls back to the refresh interval when the configured value is negative", func() {
		Expect(linkRefreshCadence(-1, 30*time.Second)).To(Equal(30 * time.Second))
	})

	It("never returns a zero period, which time.NewTicker rejects", func() {
		Expect(linkRefreshCadence(0, 0)).To(Equal(time.Second))
	})
})
