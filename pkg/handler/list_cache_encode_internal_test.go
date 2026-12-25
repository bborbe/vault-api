// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("chunked task list encoding", func() {
	makeTasks := func(n int) []vaultapi.TaskItem {
		tasks := make([]vaultapi.TaskItem, 0, n)
		for i := 0; i < n; i++ {
			tasks = append(tasks, vaultapi.TaskItem{
				ID:     "id-" + strings.Repeat("x", i%7),
				Title:  "title <&> \"quoted\" \\ \n\t ünïcode " + string(rune('a'+i%26)),
				Path:   "25 Tasks/Task " + strings.Repeat("y", i%5) + ".md",
				Status: []string{"next", "in_progress", "completed"}[i%3],
				Phase:  []string{"planning", "execution", "done"}[i%3],
				Goals:  []string{"goal-a", "goal-b"},
			})
		}
		return tasks
	}
	allIndexes := func(n int) []int {
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out
	}

	It("matches the single marshal byte for byte across chunk boundaries", func() {
		tasks := makeTasks(2*taskListEncodeChunk + 17)
		indexes := allIndexes(len(tasks))
		fields := map[string]struct{}{"id": {}, "title": {}, "path": {}, "status": {}}

		oldBody, ok := marshalTaskPart(tasks, nil)
		Expect(ok).To(BeTrue())
		newBody, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(newBody).To(Equal(oldBody))

		oldProjected, ok := marshalTaskPart(tasks, fields)
		Expect(ok).To(BeTrue())
		newProjected, ok := marshalTaskPartRows(tasks, indexes, fields)
		Expect(ok).To(BeTrue())
		Expect(newProjected).To(Equal(oldProjected))
	})

	It("matches the single marshal for empty, filtered and special-character rows", func() {
		oldBody, ok := marshalTaskPart(make([]vaultapi.TaskItem, 0), nil)
		Expect(ok).To(BeTrue())
		newBody, ok := marshalTaskPartRows(nil, nil, nil)
		Expect(ok).To(BeTrue())
		Expect(newBody).To(Equal(oldBody))
		Expect(newBody).To(Equal([]byte("[]")))

		tasks := makeTasks(20)
		indexes := []int{19, 0, 7, 3}
		selected := make([]vaultapi.TaskItem, 0, len(indexes))
		for _, idx := range indexes {
			selected = append(selected, tasks[idx])
		}
		for _, fields := range []map[string]struct{}{
			nil,
			{"id": {}},
			{"title": {}, "goals": {}},
		} {
			oldBody, ok := marshalTaskPart(selected, fields)
			Expect(ok).To(BeTrue())
			newBody, ok := marshalTaskPartRows(tasks, indexes, fields)
			Expect(ok).To(BeTrue())
			Expect(newBody).To(Equal(oldBody))
		}
	})

	It("returns no body when a chunk fails to marshal", func() {
		tasks := makeTasks(2*taskListEncodeChunk + 1)
		indexes := allIndexes(len(tasks))
		calls := 0
		body, ok := encodeTaskRows(tasks, indexes, nil, func(v any) ([]byte, error) {
			calls++
			if calls == 2 {
				return nil, errors.New("boom")
			}
			return json.Marshal(v)
		})
		Expect(ok).To(BeFalse())
		Expect(body).To(BeNil())
		Expect(calls).To(Equal(2))
	})

	It("serves the same list response through the chunked path", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		tasksDir := root + "/25 Tasks"
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(root+"/24 Goals", 0o700)).To(Succeed())
		Expect(os.MkdirAll(root+"/23 Topics", 0o700)).To(Succeed())
		for i := 0; i < 5; i++ {
			Expect(os.WriteFile(
				tasksDir+"/Task"+string(rune('A'+i))+".md",
				[]byte(
					"---\ntitle: T"+string(
						rune('A'+i),
					)+"\nstatus: next\nphase: planning\nassignee: bborbe\n---\n\nBody\n",
				),
				0o600,
			)).To(Succeed())
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		filter := vaultapi.TaskFilter{Statuses: []string{"next"}}
		items, _, gen, ok := index.QueryTaskPart(context.Background(), filter, 0)
		Expect(ok).To(BeTrue())
		oldBody, ok := marshalTaskPart(items, map[string]struct{}{"id": {}, "title": {}})
		Expect(ok).To(BeTrue())
		tasks, indexes, _, rowGen, ok := index.TaskPartRows(context.Background(), filter, 0)
		Expect(ok).To(BeTrue())
		Expect(rowGen).To(Equal(gen))
		newBody, ok := marshalTaskPartRows(
			tasks,
			indexes,
			map[string]struct{}{"id": {}, "title": {}},
		)
		Expect(ok).To(BeTrue())
		Expect(newBody).To(Equal(oldBody))
	})

	It("matches the old encoder on a real 40k vault for every list query", func() {
		vaultPath := os.Getenv("REAL_VAULT")
		if vaultPath == "" {
			Skip("REAL_VAULT not set")
		}
		ctx := context.Background()
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "tasks"
		storageConfig.GoalsDir = "Goals"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "private-agent",
			TasksDir:  "tasks",
			GoalsDir:  "Goals",
		}, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		filters := []vaultapi.TaskFilter{
			{},
			{Vault: "private-agent"},
			{Assignee: "bborbe"},
			{Statuses: []string{"next"}},
			{Statuses: []string{"in_progress"}},
			{Phases: []string{"execution"}},
		}
		fields := map[string]struct{}{"id": {}, "title": {}, "path": {}, "status": {}}
		for _, filter := range filters {
			items, _, gen, ok := index.QueryTaskPart(context.Background(), filter, 0)
			Expect(ok).To(BeTrue())
			tasks, indexes, _, rowGen, ok := index.TaskPartRows(context.Background(), filter, 0)
			Expect(ok).To(BeTrue())
			Expect(rowGen).To(Equal(gen))
			Expect(indexes).To(HaveLen(len(items)))
			for _, fieldSet := range []map[string]struct{}{nil, fields} {
				oldBody, ok := marshalTaskPart(items, fieldSet)
				Expect(ok).To(BeTrue())
				newBody, ok := marshalTaskPartRows(tasks, indexes, fieldSet)
				Expect(ok).To(BeTrue())
				Expect(newBody).To(Equal(oldBody))
			}
		}
	})
})
