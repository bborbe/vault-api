// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// barrierStorage pauses a build inside a page read until released, so a spec
// can read the index at a known point mid-rebuild.
type barrierStorage struct {
	storage.PageStorage
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *barrierStorage) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
}

var _ = Describe("Index serving during a rebuild", func() {
	It("serves the previous generation complete and unblocked until the atomic swap", func() {
		const pages = 100
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-serving-test")
		Expect(err).To(BeNil())
		defer func() { _ = os.RemoveAll(vaultPath) }()
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		goalsDir := filepath.Join(vaultPath, "24 Goals")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())
		writeGeneration := func(status string) {
			for n := 0; n < pages; n++ {
				writeFile(tasksDir, fmt.Sprintf("Task-%03d", n), taskFrontmatter(
					"status: "+status,
					"phase: execution",
					fmt.Sprintf("task_identifier: 00000000-0000-0000-0000-%012d", n),
				))
			}
		}
		writeFile(goalsDir, "A Goal", "---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n")
		writeGeneration("in_progress")
		initAndCommit(vaultPath, "generation one")

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		baseStore := storage.NewPageStorage(storageConfig)
		metrics := &testMetrics{reads: map[string]int64{}}
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, metrics)
		Expect(index.Build(ctx, baseStore)).To(Succeed())

		writeGeneration("completed")
		commitAll(vaultPath, "generation two")
		barrier := &barrierStorage{
			PageStorage: baseStore,
			entered:     make(chan struct{}),
			release:     make(chan struct{}),
		}
		buildErr := make(chan error, 1)
		go func() { buildErr <- index.Build(ctx, barrier) }()
		Eventually(barrier.entered, 10*time.Second).Should(BeClosed())

		// While the rebuild is paused mid-flight, a read must return the whole
		// previous generation and must not block on the build.
		readResult := make(chan []vaultapi.TaskItem, 1)
		go func() {
			items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
			readResult <- items
		}()
		var items []vaultapi.TaskItem
		Eventually(readResult, 2*time.Second).Should(Receive(&items))
		Expect(items).To(HaveLen(pages))
		for _, item := range items {
			Expect(item.Status).To(Equal("in_progress"))
		}

		close(barrier.release)
		Eventually(buildErr, 30*time.Second).Should(Receive(BeNil()))
		after, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(after).To(HaveLen(pages))
		for _, item := range after {
			Expect(item.Status).To(Equal("completed"))
		}
	})
})
