// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"path/filepath"

	"github.com/bborbe/vault-cli/pkg/domain"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("TaskParts", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("returns one part per served index, primary first, each with its own generation", func() {
		metrics := &testMetrics{reads: map[string]int64{}}
		primary, primaryRoot := newVaultIndex(ctx, "private-personal", metrics)
		attached, attachedRoot := newVaultIndex(ctx, "seibert-brogrammers", metrics)
		primary.Attach(attached)

		parts := primary.TaskParts(context.Background(), vaultapi.TaskFilter{})
		Expect(parts).To(HaveLen(2))
		Expect(parts[0].Vault).To(Equal("private-personal"))
		Expect(parts[1].Vault).To(Equal("seibert-brogrammers"))
		Expect(parts[0].Items).To(HaveLen(1))
		Expect(parts[1].Items).To(HaveLen(1))
		Expect(parts[0].AgeSeconds).To(BeNumerically(">=", 0))

		before := []uint64{parts[0].Generation, parts[1].Generation}

		// A change in the attached vault moves only that vault's generation, so a
		// per-part cache re-encodes only the attached vault's rows.
		attached.UpsertTask(ctx, domain.NewPage(
			map[string]any{"task_identifier": "gamma-1", "status": "in_progress"},
			domain.FileMetadata{
				Name:     "Gamma",
				FilePath: filepath.Join(attachedRoot, "25 Tasks", "Gamma.md"),
			},
			domain.Content("---\ntask_identifier: gamma-1\nstatus: in_progress\n---\nBody\n"),
		))

		after := primary.TaskParts(context.Background(), vaultapi.TaskFilter{})
		Expect(after).To(HaveLen(2))
		Expect(after[0].Generation).To(Equal(before[0]))
		Expect(after[1].Generation).To(BeNumerically(">", before[1]))
		Expect(after[0].Items).To(HaveLen(1))
		Expect(after[1].Items).To(HaveLen(2))

		// The primary's own change moves the primary's part only.
		primary.UpsertTask(ctx, domain.NewPage(
			map[string]any{"task_identifier": "delta-1", "status": "in_progress"},
			domain.FileMetadata{
				Name:     "Delta",
				FilePath: filepath.Join(primaryRoot, "25 Tasks", "Delta.md"),
			},
			domain.Content("---\ntask_identifier: delta-1\nstatus: in_progress\n---\nBody\n"),
		))
		final := primary.TaskParts(context.Background(), vaultapi.TaskFilter{})
		Expect(final[0].Generation).To(BeNumerically(">", after[0].Generation))
		Expect(final[1].Generation).To(Equal(after[1].Generation))
		Expect(final[0].Items).To(HaveLen(2))
		Expect(final[1].Items).To(HaveLen(2))
	})

	It("reads per-index versions without rows and queries one part by position", func() {
		metrics := &testMetrics{reads: map[string]int64{}}
		primary, _ := newVaultIndex(ctx, "private-personal", metrics)
		attached, _ := newVaultIndex(ctx, "seibert-brogrammers", metrics)
		primary.Attach(attached)

		versions := primary.TaskPartVersions()
		Expect(versions).To(HaveLen(2))
		Expect(versions[0].Vault).To(Equal("private-personal"))
		Expect(versions[1].Vault).To(Equal("seibert-brogrammers"))

		parts := primary.TaskParts(context.Background(), vaultapi.TaskFilter{})
		Expect(versions[0].Generation).To(Equal(parts[0].Generation))
		Expect(versions[1].Generation).To(Equal(parts[1].Generation))

		items, _, gen, ok := primary.QueryTaskPart(context.Background(), vaultapi.TaskFilter{}, 0)
		Expect(ok).To(BeTrue())
		Expect(gen).To(Equal(versions[0].Generation))
		Expect(items).To(HaveLen(1))
		Expect(items[0].Vault).To(Equal("private-personal"))

		items, _, gen, ok = primary.QueryTaskPart(context.Background(), vaultapi.TaskFilter{}, 1)
		Expect(ok).To(BeTrue())
		Expect(gen).To(Equal(versions[1].Generation))
		Expect(items).To(HaveLen(1))
		Expect(items[0].Vault).To(Equal("seibert-brogrammers"))

		_, _, _, ok = primary.QueryTaskPart(context.Background(), vaultapi.TaskFilter{}, 2)
		Expect(ok).To(BeFalse())
		_, _, _, ok = primary.QueryTaskPart(context.Background(), vaultapi.TaskFilter{}, -1)
		Expect(ok).To(BeFalse())
	})
})
