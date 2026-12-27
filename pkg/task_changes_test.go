// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"os"
	"path/filepath"

	"github.com/bborbe/vault/pkg/domain"
	"github.com/bborbe/vault/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("Task row change log", func() {
	var (
		ctx   context.Context
		index *vaultapi.Index
		root  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		index, root = newVaultIndex(
			ctx,
			"private-personal",
			&testMetrics{reads: map[string]int64{}},
		)
	})

	upsertPage := func(name, status string) *domain.Page {
		return domain.NewPage(
			map[string]any{"title": name, "status": status, "phase": "execution"},
			domain.FileMetadata{
				Name:     name,
				FilePath: filepath.Join(root, "25 Tasks", name+".md"),
			},
			domain.Content("---\ntitle: "+name+"\nstatus: "+status+
				"\nphase: execution\n---\n\nBody\n"),
		)
	}

	It("records an upsert's position and a removal's key", func() {
		state, ok := index.TaskPartState(0)
		Expect(ok).To(BeTrue())
		start := state.TaskGen

		noChange := index.TaskPartUpdate(ctx, vaultapi.TaskFilter{}, 0, start)
		Expect(noChange.OK).To(BeTrue())
		Expect(noChange.Covered).To(BeTrue())
		Expect(noChange.Changes).To(BeEmpty())

		index.UpsertTask(ctx, upsertPage("Beta", "next"))
		upserted := index.TaskPartUpdate(ctx, vaultapi.TaskFilter{}, 0, start)
		Expect(upserted.OK).To(BeTrue())
		Expect(upserted.Covered).To(BeTrue())
		Expect(upserted.Tasks).To(HaveLen(2))
		Expect(upserted.Changes).To(Equal([]vaultapi.TaskRowChange{
			{Key: "25 Tasks/Beta.md", Index: 1},
		}))
		Expect(upserted.TaskGen).To(BeNumerically(">", start))

		// Replacing a row keeps its position.
		index.UpsertTask(ctx, upsertPage("Beta", "in_progress"))
		replaced := index.TaskPartUpdate(ctx, vaultapi.TaskFilter{}, 0, upserted.TaskGen)
		Expect(replaced.Covered).To(BeTrue())
		Expect(replaced.Changes).To(Equal([]vaultapi.TaskRowChange{
			{Key: "25 Tasks/Beta.md", Index: 1},
		}))

		// Removing the row reports its key and no position.
		removed, ok := index.RemoveTask("25 Tasks/Beta.md")
		Expect(ok).To(BeTrue())
		Expect(removed.Path).To(Equal("25 Tasks/Beta.md"))
		afterRemove := index.TaskPartUpdate(ctx, vaultapi.TaskFilter{}, 0, replaced.TaskGen)
		Expect(afterRemove.Covered).To(BeTrue())
		Expect(afterRemove.Tasks).To(HaveLen(1))
		Expect(afterRemove.Changes).To(Equal([]vaultapi.TaskRowChange{
			{Key: "25 Tasks/Beta.md", Index: -1, Removed: true},
		}))
	})

	It("does not advance the task generation for a goal change", func() {
		before, ok := index.TaskPartState(0)
		Expect(ok).To(BeTrue())
		index.UpsertGoal(ctx, domain.NewPage(
			map[string]any{"page_type": "goal", "status": "in_progress"},
			domain.FileMetadata{
				Name:     "Goal One",
				FilePath: filepath.Join(root, "24 Goals", "Goal One.md"),
			},
			domain.Content("---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n"),
		))
		after, ok := index.TaskPartState(0)
		Expect(ok).To(BeTrue())
		Expect(after.TaskGen).To(Equal(before.TaskGen))
		Expect(after.Generation).To(BeNumerically(">", before.Generation))
	})

	It("resets the log on a full build so an older part rebuilds in full", func() {
		before, ok := index.TaskPartState(0)
		Expect(ok).To(BeTrue())
		index.UpsertTask(ctx, upsertPage("Beta", "next"))
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		Expect(index.Build(ctx, storage.NewPageStorage(storageConfig))).To(Succeed())

		update := index.TaskPartUpdate(ctx, vaultapi.TaskFilter{}, 0, before.TaskGen)
		Expect(update.OK).To(BeTrue())
		Expect(update.Covered).To(BeFalse())
		_, _, covered := index.TaskChangesSince(before.TaskGen)
		Expect(covered).To(BeFalse())

		after, ok := index.TaskPartState(0)
		Expect(ok).To(BeTrue())
		Expect(after.TaskGen).To(BeNumerically(">", before.TaskGen))
		fresh := index.TaskPartUpdate(ctx, vaultapi.TaskFilter{}, 0, after.TaskGen)
		Expect(fresh.Covered).To(BeTrue())
	})

	It("reports a batch's final positions after upserts and removals", func() {
		root, err := os.MkdirTemp("", "vault-api-task-changes-batch")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(root) })
		tasksDir := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Alpha.md"),
			[]byte("---\ntitle: Alpha\nstatus: next\nphase: planning\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Beta.md"),
			[]byte("---\ntitle: Beta\nstatus: next\nphase: planning\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store := storage.NewPageStorage(storageConfig)
		batchIndex := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		Expect(batchIndex.Build(ctx, store)).To(Succeed())
		before, ok := batchIndex.TaskPartState(0)
		Expect(ok).To(BeTrue())

		// One tick removes Alpha (first) and adds Gamma (last): the final
		// positions must reflect the removals, not the apply order.
		Expect(os.Remove(filepath.Join(tasksDir, "Alpha.md"))).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Gamma.md"),
			[]byte("---\ntitle: Gamma\nstatus: next\nphase: planning\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())
		applied := vaultapi.ApplyPageChanges(ctx, batchIndex, store, []vaultapi.PageChange{
			{Name: "Alpha", Path: "25 Tasks/Alpha.md", Deleted: true},
			{Name: "Gamma", Path: "25 Tasks/Gamma.md"},
		})
		Expect(applied).To(BeTrue())

		update := batchIndex.TaskPartUpdate(ctx, vaultapi.TaskFilter{}, 0, before.TaskGen)
		Expect(update.OK).To(BeTrue())
		Expect(update.Covered).To(BeTrue())
		Expect(update.Tasks).To(HaveLen(2))
		Expect(update.Changes).To(ConsistOf(
			vaultapi.TaskRowChange{Key: "25 Tasks/Alpha.md", Index: -1, Removed: true},
			vaultapi.TaskRowChange{Key: "25 Tasks/Gamma.md", Index: 1},
		))
	})
})
