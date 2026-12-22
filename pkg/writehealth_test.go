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
)

type fakeWriteHealth struct {
	stalled bool
	reason  string
}

func (f *fakeWriteHealth) Stalled() (bool, string) {
	return f.stalled, f.reason
}

var _ = Describe("Readiness write-stall signal", func() {
	It("fails readiness while a git-rest round-trip is stalled", func() {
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
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath:  vaultPath,
			VaultName:  "test",
			TasksDir:   "25 Tasks",
			GoalsDir:   "24 Goals",
			StaleAfter: 5 * time.Minute,
		}, &testMetrics{reads: map[string]int64{}})
		Expect(index.Build(ctx, store)).To(Succeed())
		index.Verify()

		health := &fakeWriteHealth{}
		index.SetWriteHealth(health)
		Expect(index.Readiness().Ready).To(BeTrue())

		health.stalled = true
		health.reason = "put claim ref timed out after 10s"
		readiness := index.Readiness()
		Expect(readiness.Ready).To(BeFalse())
		Expect(readiness.WriteStall).To(BeTrue())
		Expect(readiness.WriteStallReason).To(Equal("put claim ref timed out after 10s"))

		// Control run: a healthy write path leaves readiness green again.
		health.stalled = false
		health.reason = ""
		readiness = index.Readiness()
		Expect(readiness.Ready).To(BeTrue())
		Expect(readiness.WriteStall).To(BeFalse())
		Expect(readiness.WriteStallReason).To(BeEmpty())
	})
})
