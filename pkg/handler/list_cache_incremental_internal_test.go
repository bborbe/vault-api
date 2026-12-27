// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bborbe/vault/pkg/domain"
	"github.com/bborbe/vault/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// newIncrementalTestIndex builds a vault of n open task pages and indexes it.
func newIncrementalTestIndex(root string, n int) (*vaultapi.Index, string) {
	tasksDir := filepath.Join(root, "25 Tasks")
	Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
	Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
	Expect(os.MkdirAll(filepath.Join(root, "23 Topics"), 0o700)).To(Succeed())
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("Task %03d", i)
		content := "---\ntitle: " + name + "\nstatus: next\nphase: planning\n---\n\nBody\n"
		Expect(os.WriteFile(filepath.Join(tasksDir, name+".md"), []byte(content), 0o600)).
			To(Succeed())
	}
	storageConfig := storage.DefaultConfig()
	storageConfig.TasksDir = "25 Tasks"
	storageConfig.GoalsDir = "24 Goals"
	storageConfig.TopicsDir = "23 Topics"
	index := vaultapi.NewIndex(vaultapi.Config{
		VaultPath: root,
		VaultName: "test",
		TasksDir:  "25 Tasks",
		GoalsDir:  "24 Goals",
		TopicsDir: "23 Topics",
	}, vaultapi.NewNoopMetrics())
	Expect(index.Build(context.Background(), storage.NewPageStorage(storageConfig))).To(Succeed())
	return index, tasksDir
}

// incrementalTaskPage builds the page UpsertTask applies for one task.
func incrementalTaskPage(tasksDir, name, status, phase string) *domain.Page {
	content := "---\ntitle: " + name + "\nstatus: " + status + "\nphase: " + phase +
		"---\n\nBody\n"
	return domain.NewPage(
		map[string]any{"title": name, "status": status, "phase": phase},
		domain.FileMetadata{Name: name, FilePath: filepath.Join(tasksDir, name+".md")},
		domain.Content(content),
	)
}

// partInner returns the items-array bytes of a cached task list response.
func partInner(body []byte) []byte {
	const prefix = `{"items":[`
	suffix := []byte(`],"total":`)
	Expect(string(body[:len(prefix)])).To(Equal(prefix))
	at := bytes.Index(body, suffix)
	Expect(at).To(BeNumerically(">=", len(prefix)))
	return body[len(prefix):at]
}

type incrementalListEnvelope struct {
	Items []map[string]any `json:"items"`
	Total int              `json:"total"`
}

var _ = Describe("listCache incremental parts", func() {
	ctx := context.Background()

	fetch := func(
		index *vaultapi.Index,
		cache *listCache,
		filter vaultapi.TaskFilter,
		fields map[string]struct{},
		query url.Values,
	) []byte {
		recorder := httptest.NewRecorder()
		writeCachedTaskList(ctx, recorder, index, cache, filter, fields, query)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		return recorder.Body.Bytes()
	}

	expectedInner := func(
		index *vaultapi.Index,
		filter vaultapi.TaskFilter,
		fields map[string]struct{},
	) []byte {
		tasks, indexes, _, _, ok := index.TaskPartRows(ctx, filter, 0)
		Expect(ok).To(BeTrue())
		expected, ok := marshalTaskPartRows(tasks, indexes, fields)
		Expect(ok).To(BeTrue())
		return jsonArrayInner(expected)
	}

	It("re-encodes only the changed rows for a burst of generation changes", func() {
		root := GinkgoT().TempDir()
		index, tasksDir := newIncrementalTestIndex(root, 50)
		cache := newListCache()

		first := fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})
		Expect(cache.partRebuilds.Load()).To(Equal(int64(1)))
		Expect(cache.partSplices.Load()).To(Equal(int64(0)))
		walked := cache.rowMarshals.Load() + cache.rowReuses.Load()
		Expect(walked).To(Equal(int64(50)))
		Expect(partInner(first)).To(Equal(expectedInner(index, vaultapi.TaskFilter{}, nil)))

		// A burst of five generation changes, one row each: every read must
		// see the change, and no read may walk the whole row set again.
		for i := 0; i < 5; i++ {
			name := fmt.Sprintf("Task %03d", i)
			index.UpsertTask(ctx, incrementalTaskPage(tasksDir, name, "in_progress", "execution"))
			body := fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})
			Expect(string(body)).To(ContainSubstring(`"status":"in_progress"`))
			Expect(partInner(body)).To(Equal(expectedInner(index, vaultapi.TaskFilter{}, nil)))
		}
		Expect(cache.partRebuilds.Load()).To(Equal(int64(1)),
			"a burst of generation changes must not rebuild the part from scratch")
		Expect(cache.partSplices.Load()).To(Equal(int64(5)))
		Expect(cache.rowMarshals.Load()+cache.rowReuses.Load()).To(Equal(walked),
			"no row may be walked or hashed again")
	})

	It("reuses the body when only a goal changes", func() {
		root := GinkgoT().TempDir()
		index, _ := newIncrementalTestIndex(root, 20)
		cache := newListCache()
		first := fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})
		rebuilds := cache.partRebuilds.Load()
		splices := cache.partSplices.Load()
		walked := cache.rowMarshals.Load() + cache.rowReuses.Load()

		index.UpsertGoal(ctx, domain.NewPage(
			map[string]any{"page_type": "goal", "status": "in_progress"},
			domain.FileMetadata{
				Name:     "Goal One",
				FilePath: filepath.Join(root, "24 Goals", "Goal One.md"),
			},
			domain.Content("---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n"),
		))
		second := fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})
		Expect(cache.partRebuilds.Load()).To(Equal(rebuilds))
		Expect(cache.partSplices.Load()).To(Equal(splices))
		Expect(cache.rowMarshals.Load() + cache.rowReuses.Load()).To(Equal(walked))
		Expect(partInner(second)).To(Equal(partInner(first)))
	})

	It("splices rows in and out of a filtered projection in index order", func() {
		root := GinkgoT().TempDir()
		index, tasksDir := newIncrementalTestIndex(root, 6)
		cache := newListCache()
		filter := vaultapi.TaskFilter{Statuses: []string{"next"}}
		query := url.Values{"status": {"next"}, "fields": {"id,title,path,status,phase"}}
		fields := map[string]struct{}{
			"id": {}, "title": {}, "path": {}, "status": {}, "phase": {},
		}

		fetch(index, cache, filter, fields, query)
		Expect(cache.partRebuilds.Load()).To(Equal(int64(1)))
		walked := cache.rowMarshals.Load() + cache.rowReuses.Load()

		// Complete a task in the middle: it leaves the filtered part.
		index.UpsertTask(ctx, incrementalTaskPage(tasksDir, "Task 003", "completed", "execution"))
		body := fetch(index, cache, filter, fields, query)
		Expect(string(body)).NotTo(ContainSubstring(`"title":"Task 003"`))
		Expect(partInner(body)).To(Equal(expectedInner(index, filter, fields)))

		// Reopen it: it re-enters at its tasks-slice position, in the middle.
		index.UpsertTask(ctx, incrementalTaskPage(tasksDir, "Task 003", "next", "execution"))
		body = fetch(index, cache, filter, fields, query)
		Expect(string(body)).To(ContainSubstring(`"title":"Task 003"`))
		Expect(partInner(body)).To(Equal(expectedInner(index, filter, fields)))

		// Add a task at the end, then remove one in the middle.
		index.UpsertTask(ctx, incrementalTaskPage(tasksDir, "Task 006", "next", "planning"))
		body = fetch(index, cache, filter, fields, query)
		Expect(string(body)).To(ContainSubstring(`"title":"Task 006"`))
		Expect(partInner(body)).To(Equal(expectedInner(index, filter, fields)))

		index.RemoveTask("25 Tasks/Task 001.md")
		body = fetch(index, cache, filter, fields, query)
		Expect(string(body)).NotTo(ContainSubstring(`"title":"Task 001"`))
		Expect(partInner(body)).To(Equal(expectedInner(index, filter, fields)))

		Expect(cache.partRebuilds.Load()).To(Equal(int64(1)))
		Expect(cache.rowMarshals.Load() + cache.rowReuses.Load()).To(Equal(walked))
	})

	It("rebuilds in full after a full build resets the change log", func() {
		root := GinkgoT().TempDir()
		index, tasksDir := newIncrementalTestIndex(root, 10)
		cache := newListCache()
		fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})
		Expect(cache.partRebuilds.Load()).To(Equal(int64(1)))

		// A full build swaps the whole task slice; the change log is reset.
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Task 004.md"),
			[]byte("---\ntitle: Task 004\nstatus: completed\nphase: execution\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		Expect(index.Build(ctx, storage.NewPageStorage(storageConfig))).To(Succeed())

		body := fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})
		Expect(cache.partRebuilds.Load()).To(Equal(int64(2)))
		Expect(string(body)).To(ContainSubstring(`"status":"completed"`))
		Expect(partInner(body)).To(Equal(expectedInner(index, vaultapi.TaskFilter{}, nil)))
	})

	It("splices even when the row cache was evicted", func() {
		root := GinkgoT().TempDir()
		index, tasksDir := newIncrementalTestIndex(root, 30)
		cache := newListCache()
		fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})
		walked := cache.rowMarshals.Load() + cache.rowReuses.Load()
		// Drop the row cache entirely: the part snapshot still carries every
		// row's bytes, so an incremental update must not re-encode them.
		cache.rowsMu.Lock()
		cache.rowSets = map[string]*rowSet{}
		cache.rowOrder = nil
		cache.rowTotalBytes = 0
		cache.rowsMu.Unlock()

		index.UpsertTask(ctx, incrementalTaskPage(tasksDir, "Task 007", "completed", "execution"))
		body := fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})
		Expect(cache.partRebuilds.Load()).To(Equal(int64(1)))
		Expect(cache.rowMarshals.Load() + cache.rowReuses.Load()).To(Equal(walked))
		Expect(string(body)).To(ContainSubstring(`"status":"completed"`))
		Expect(partInner(body)).To(Equal(expectedInner(index, vaultapi.TaskFilter{}, nil)))
	})

	It("serves a fresh, whole body under concurrent reads and changes", func() {
		root := GinkgoT().TempDir()
		index, tasksDir := newIncrementalTestIndex(root, 40)
		cache := newListCache()
		fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})

		var stop atomic.Bool
		var wg sync.WaitGroup
		var failure atomic.Value
		fail := func(format string, args ...any) {
			failure.Store(fmt.Sprintf(format, args...))
			stop.Store(true)
		}
		for r := 0; r < 6; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					recorder := httptest.NewRecorder()
					writeCachedTaskList(
						ctx, recorder, index, cache, vaultapi.TaskFilter{}, nil, url.Values{},
					)
					if recorder.Code != http.StatusOK {
						fail("status %d", recorder.Code)
						return
					}
					var envelope incrementalListEnvelope
					if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
						fail("invalid JSON body: %v", err)
						return
					}
					if envelope.Total != len(envelope.Items) {
						fail("torn body: total %d, items %d", envelope.Total, len(envelope.Items))
						return
					}
					seen := map[string]struct{}{}
					for _, item := range envelope.Items {
						path, _ := item["path"].(string)
						if path == "" {
							fail("item without path")
							return
						}
						if _, duplicate := seen[path]; duplicate {
							fail("duplicate row %q", path)
							return
						}
						seen[path] = struct{}{}
					}
				}
			}()
		}
		for i := 0; i < 12; i++ {
			name := fmt.Sprintf("Task %03d", i)
			status := "in_progress"
			if i%2 == 0 {
				status = "completed"
			}
			index.UpsertTask(ctx, incrementalTaskPage(tasksDir, name, status, "execution"))
			time.Sleep(time.Millisecond)
		}
		stop.Store(true)
		wg.Wait()
		Expect(failure.Load()).To(BeNil())

		// The final read returns every change.
		final := fetch(index, cache, vaultapi.TaskFilter{}, nil, url.Values{})
		Expect(partInner(final)).To(Equal(expectedInner(index, vaultapi.TaskFilter{}, nil)))
	})
})

// benchmarkTasks builds a realistic task row set for the part benchmarks.
func benchmarkTasks(n int) []vaultapi.TaskItem {
	at := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	tasks := make([]vaultapi.TaskItem, n)
	for i := range tasks {
		tasks[i] = vaultapi.TaskItem{
			ID:        fmt.Sprintf("id-%06d", i),
			Path:      fmt.Sprintf("25 Tasks/Task %06d.md", i),
			Title:     fmt.Sprintf("Task %06d", i),
			Status:    "next",
			Phase:     "planning",
			Goals:     []string{"goal-a"},
			Vault:     "private-personal",
			UpdatedAt: &at,
		}
	}
	return tasks
}

func benchmarkIndexes(n int) []int {
	indexes := make([]int, n)
	for i := range indexes {
		indexes[i] = i
	}
	return indexes
}

func BenchmarkTaskPartWarmRebuild(b *testing.B) {
	tasks := benchmarkTasks(10000)
	indexes := benchmarkIndexes(len(tasks))
	fields := map[string]struct{}{
		"id": {}, "title": {}, "path": {}, "status": {}, "phase": {}, "goals": {}, "updated_at": {},
	}
	cache := newListCache()
	cache.marshalTaskPartSnapshot("0\x00proj", tasks, indexes, fields)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache.marshalTaskPartSnapshot("0\x00proj", tasks, indexes, fields)
	}
}

func BenchmarkTaskPartSplice(b *testing.B) {
	tasks := benchmarkTasks(10000)
	indexes := benchmarkIndexes(len(tasks))
	fields := map[string]struct{}{
		"id": {}, "title": {}, "path": {}, "status": {}, "phase": {}, "goals": {}, "updated_at": {},
	}
	cache := newListCache()
	_, prev, ok := cache.marshalTaskPartSnapshot("0\x00proj", tasks, indexes, fields)
	if !ok {
		b.Fatal("initial build failed")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tasks[5000].Title = fmt.Sprintf("changed %d", i)
		update := vaultapi.TaskPartUpdate{
			Tasks:      tasks,
			Indexes:    indexes,
			Changes:    []vaultapi.TaskRowChange{{Key: tasks[5000].Path, Index: 5000}},
			TaskGen:    uint64(i + 1),
			Generation: uint64(i + 2),
			Covered:    true,
		}
		_, snapshot, ok := cache.applyPartChanges(prev, update, fields)
		if !ok {
			b.Fatal("splice failed")
		}
		prev = snapshot
	}
}
