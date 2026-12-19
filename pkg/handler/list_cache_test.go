// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

// The task list memoises its serialised items keyed on the index version, so a
// poll of the same query no longer projects and encodes every row. These specs
// pin the two halves that keep that safe: an index change — in the primary or an
// attached vault — must invalidate the entry, and every field that moves without
// an index change (the request clock for `due=now`, the index age) must still be
// read fresh.
var _ = Describe("Task list response cache", func() {
	const secret = "test-secret"

	var (
		ctx    context.Context
		router http.Handler
	)

	newVault := func(name string, tasks map[string]string) (*vaultapi.Index, string) {
		root := GinkgoT().TempDir()
		tasksDir := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "23 Topics"), 0o700)).To(Succeed())
		for title, frontmatter := range tasks {
			Expect(os.WriteFile(
				filepath.Join(tasksDir, title+".md"),
				[]byte("---\n"+frontmatter+"\n---\n\nBody\n"),
				0o600,
			)).To(Succeed())
		}
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		config.TopicsDir = "23 Topics"
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: name,
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, fakeMetrics{})
		Expect(index.Build(ctx, storage.NewPageStorage(config))).To(Succeed())
		return index, root
	}

	newRouter := func(index *vaultapi.Index, root string, clock libtime.CurrentDateTime) http.Handler {
		return handler.NewHandler(
			ctx, index, newTestStore(), secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	}

	fixedClock := func() libtime.CurrentDateTime {
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 19, 12, 0, 0, 0, time.UTC))
		return clock
	}

	get := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		return recorder
	}

	itemsOf := func(path string) []map[string]any {
		var body struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
		}
		Expect(json.Unmarshal(get(path).Body.Bytes(), &body)).To(Succeed())
		Expect(body.Total).To(Equal(len(body.Items)))
		return body.Items
	}

	titlesOf := func(path string) []string {
		items := itemsOf(path)
		titles := make([]string, 0, len(items))
		for _, item := range items {
			title, ok := item["title"].(string)
			Expect(ok).To(BeTrue())
			titles = append(titles, title)
		}
		return titles
	}

	ageOf := func(path string) int64 {
		var body struct {
			IndexAgeSeconds int64 `json:"index_age_seconds"`
		}
		Expect(json.Unmarshal(get(path).Body.Bytes(), &body)).To(Succeed())
		return body.IndexAgeSeconds
	}

	taskPage := func(root, name, identifier, status string) *domain.Page {
		return domain.NewPage(
			map[string]any{"task_identifier": identifier, "status": status},
			domain.FileMetadata{
				Name:     name,
				FilePath: filepath.Join(root, "25 Tasks", name+".md"),
			},
			domain.Content("---\ntask_identifier: "+identifier+"\nstatus: "+status+"\n---\nbody\n"),
		)
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("invalidates when the primary index changes a row or removes it", func() {
		index, root := newVault("private-personal", map[string]string{
			"Alpha": "status: in_progress\n",
		})
		router = newRouter(index, root, fixedClock())

		Expect(titlesOf("/api/v1/tasks?status=in_progress&fields=title")).To(ConsistOf("Alpha"))

		// Same path, new status: the row set changes while the index version moves.
		index.UpsertTask(ctx, taskPage(root, "Alpha", "alpha-1", "completed"))
		Expect(titlesOf("/api/v1/tasks?status=in_progress&fields=title")).To(BeEmpty())
		Expect(titlesOf("/api/v1/tasks?status=completed&fields=title")).To(ConsistOf("Alpha"))

		index.UpsertTask(ctx, taskPage(root, "Bravo", "bravo-1", "completed"))
		Expect(titlesOf("/api/v1/tasks?status=completed&fields=title")).
			To(ConsistOf("Alpha", "Bravo"))

		removed, ok := index.RemoveTask("25 Tasks/Bravo.md")
		Expect(ok).To(BeTrue())
		Expect(removed.Title).To(Equal("Bravo"))
		Expect(titlesOf("/api/v1/tasks?status=completed&fields=title")).To(ConsistOf("Alpha"))
	})

	It("invalidates when an attached vault changes", func() {
		primary, primaryRoot := newVault("private-personal", map[string]string{
			"Alpha": "status: in_progress\n",
		})
		attached, attachedRoot := newVault("seibert-brogrammers", map[string]string{
			"Beta": "status: in_progress\n",
		})
		primary.Attach(attached)
		router = newRouter(primary, primaryRoot, fixedClock())

		Expect(titlesOf("/api/v1/tasks?fields=title")).To(ConsistOf("Alpha", "Beta"))

		attached.UpsertTask(
			ctx,
			taskPage(attachedRoot, "Gamma", "gamma-1", "in_progress"),
		)
		Expect(titlesOf("/api/v1/tasks?fields=title")).
			To(ConsistOf("Alpha", "Beta", "Gamma"))
	})

	It("keeps distinct filters and projections in distinct entries", func() {
		index, root := newVault("private-personal", map[string]string{
			"Alpha": "status: in_progress\n",
			"Bravo": "status: next\n",
		})
		router = newRouter(index, root, fixedClock())

		Expect(titlesOf("/api/v1/tasks?status=in_progress&fields=title")).
			To(ConsistOf("Alpha"))
		Expect(titlesOf("/api/v1/tasks?status=next&fields=title")).
			To(ConsistOf("Bravo"))

		projected := itemsOf("/api/v1/tasks?status=in_progress&fields=title,status")
		Expect(projected).To(HaveLen(1))
		Expect(projected[0]).To(HaveKey("title"))
		Expect(projected[0]).To(HaveKey("status"))
		Expect(projected[0]).NotTo(HaveKey("phase"))

		full := itemsOf("/api/v1/tasks?status=in_progress")
		Expect(full).To(HaveLen(1))
		Expect(full[0]).To(HaveKey("phase"))
	})

	It("does not serve a stale due=now set when the clock advances", func() {
		index, root := newVault("private-personal", map[string]string{
			"Ready":    "status: in_progress\n",
			"Deferred": "status: in_progress\ndefer_date: \"2026-12-20\"\n",
		})
		clock := fixedClock()
		router = newRouter(index, root, clock)

		Expect(titlesOf("/api/v1/tasks?due=now&fields=title")).To(ConsistOf("Ready"))

		clock.SetNow(libtime.NewDateTime(2026, 12, 21, 12, 0, 0, 0, time.UTC))
		Expect(titlesOf("/api/v1/tasks?due=now&fields=title")).
			To(ConsistOf("Ready", "Deferred"))
	})

	It("writes index_age_seconds fresh on a cache hit", func() {
		index, root := newVault("private-personal", map[string]string{
			"Alpha": "status: in_progress\n",
		})
		router = newRouter(index, root, fixedClock())

		first := ageOf("/api/v1/tasks?fields=title")
		time.Sleep(1100 * time.Millisecond)
		second := ageOf("/api/v1/tasks?fields=title")
		Expect(second).To(BeNumerically(">", first))
	})
})
