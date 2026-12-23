// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
)

var _ = Describe("Readiness write-stall signal", func() {
	It("reports a sustained stall without failing readiness", func() {
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-write-stall-test")
		Expect(err).To(BeNil())
		defer os.RemoveAll(vaultPath)
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		writeFetchHead(vaultPath, time.Now())

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store := storage.NewPageStorage(storageConfig)
		metrics := &testMetrics{reads: map[string]int64{}}
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath:  vaultPath,
			VaultName:  "test",
			TasksDir:   "25 Tasks",
			GoalsDir:   "24 Goals",
			StaleAfter: 5 * time.Minute,
		}, metrics)
		Expect(index.Build(ctx, store)).To(Succeed())
		index.Verify()

		now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
		health := gitrest.NewHealthWithClock(func() time.Time { return now })
		index.SetWriteHealth(health)
		Expect(index.Readiness().Ready).To(BeTrue())

		// One slow call is a blip: neither the stall flag nor the gauge trips.
		health.Record("put claim ref", 10*time.Second, nil)
		readiness := index.Readiness()
		Expect(readiness.Ready).To(BeTrue())
		Expect(readiness.WriteStall).To(BeFalse())
		Expect(metrics.writeStalled).To(BeFalse())

		// A sustained stall sets the separate signal while readiness stays ready,
		// so the single replica stays in its Service endpoints.
		for i := 1; i < gitrest.DefaultWriteStallMinStalls; i++ {
			health.Record("put claim ref", 10*time.Second, nil)
		}
		readiness = index.Readiness()
		Expect(readiness.Ready).To(BeTrue())
		Expect(readiness.WriteStall).To(BeTrue())
		Expect(readiness.WriteStallReason).To(ContainSubstring("put claim ref"))
		Expect(metrics.writeStalled).To(BeTrue())

		// Control run: the stall window expires and the signal clears.
		now = now.Add(gitrest.DefaultWriteStallWindow + time.Second)
		readiness = index.Readiness()
		Expect(readiness.Ready).To(BeTrue())
		Expect(readiness.WriteStall).To(BeFalse())
		Expect(readiness.WriteStallReason).To(BeEmpty())
		Expect(metrics.writeStalled).To(BeFalse())
	})
})
