// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Refresh batch allocation", func() {
	var (
		ctx       context.Context
		vaultPath string
		store     storage.PageStorage
		index     *Index
	)

	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", vaultPath}, args...)...)
		out, err := cmd.CombinedOutput()
		Expect(err).To(BeNil(), "git %v: %s", args, string(out))
	}

	writeTask := func(n int, status string) {
		content := fmt.Sprintf(
			"---\nstatus: %s\nphase: execution\n"+
				"task_identifier: 00000000-0000-0000-0000-%012d\n---\n\nBody %d\n",
			status, n, n,
		)
		path := filepath.Join(vaultPath, "25 Tasks", fmt.Sprintf("Task-%05d.md", n))
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-refresh-batch")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		for _, dir := range []string{"25 Tasks", "24 Goals", "23 Topics"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o700)).To(Succeed())
		}
		git("init", "-q")
		git("config", "user.email", "test@local")
		git("config", "user.name", "test")
		const pages = 3000
		for n := 0; n < pages; n++ {
			writeTask(n, "next")
		}
		git("add", "-A")
		git("commit", "-qm", "seed")

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store = storage.NewPageStorage(storageConfig)
		index = NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
	})

	It("allocates about one task slice for a 30-page refresh, not 30", func() {
		const changedPages = 30
		for n := 0; n < changedPages; n++ {
			writeTask(n, "completed")
		}
		sliceBytes := uint64(len(index.tasks)) * uint64(unsafe.Sizeof(TaskItem{}))

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		changed, parsed, err := index.RefreshChanged(ctx, store)
		runtime.ReadMemStats(&after)
		Expect(err).To(BeNil())
		Expect(changed).To(Equal(changedPages))
		Expect(parsed).To(Equal(changedPages))

		allocated := after.TotalAlloc - before.TotalAlloc
		GinkgoWriter.Printf(
			"refresh of %d pages on %d tasks allocated %.1f MiB (one slice = %.1f MiB)",
			changedPages,
			len(index.tasks),
			float64(allocated)/(1024*1024),
			float64(sliceBytes)/(1024*1024),
		)
		// One fresh slice per tick plus the per-tick lookup rebuilds; 30 per-page
		// copies would be ~30x the slice.
		Expect(allocated).To(BeNumerically("<", 4*sliceBytes))
	})

	It("keeps a reader's old task slice unchanged across a refresh", func() {
		index.mu.RLock()
		old := index.tasks
		oldFirst := old[0]
		index.mu.RUnlock()
		Expect(oldFirst.Status).To(Equal("next"))

		writeTask(0, "completed")
		_, parsed, err := index.RefreshChanged(ctx, store)
		Expect(err).To(BeNil())
		Expect(parsed).To(Equal(1))

		Expect(old[0]).To(Equal(oldFirst), "a reader holding the old slice must see it unchanged")
		Expect(index.tasks[0].Status).To(Equal("completed"))
		Expect(&old[0]).NotTo(Equal(&index.tasks[0]), "the refresh must publish a fresh slice")
	})
})
