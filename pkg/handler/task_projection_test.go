// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

// `fields` is a projection and `running` is a filter, and the two must not be
// confused: a projection may never change the row set (a consumer narrowing the
// fields it reads must still receive every row it is entitled to), while `running`
// exists so a consumer wanting the few running rows stops listing the whole vault.
// These specs pin both, and pin the refusal of a misspelled field — a silently
// dropped field would read as an empty value rather than as a bad request.
var _ = Describe("Task list projection and running filter", func() {
	const secret = "test-secret"

	var (
		ctx    context.Context
		router http.Handler
	)

	newVault := func(
		name string, tasks, goals, topics map[string]string,
	) (*vaultapi.Index, string) {
		root := GinkgoT().TempDir()
		tasksDir := filepath.Join(root, "25 Tasks")
		goalsDir := filepath.Join(root, "24 Goals")
		topicsDir := filepath.Join(root, "23 Topics")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		for title, frontmatter := range tasks {
			Expect(os.WriteFile(
				filepath.Join(tasksDir, title+".md"),
				[]byte("---\n"+frontmatter+"\n---\n\nBody\n"),
				0o600,
			)).To(Succeed())
		}
		for title, frontmatter := range goals {
			Expect(os.WriteFile(
				filepath.Join(goalsDir, title+".md"),
				[]byte("---\n"+frontmatter+"\n---\n\nBody\n"),
				0o600,
			)).To(Succeed())
		}
		for title, frontmatter := range topics {
			Expect(os.WriteFile(
				filepath.Join(topicsDir, title+".md"),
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

	// newVaultFromFixtures builds a vault whose task pages are the named files
	// under testdata/taskitem-fields, copied verbatim. The pages live as files
	// rather than as inline frontmatter so the YAML under test stays readable and
	// diffable — one page per file, as the task's SC2 requires.
	newVaultFromFixtures := func(name string, fixtures ...string) (*vaultapi.Index, string) {
		root := GinkgoT().TempDir()
		tasksDir := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "23 Topics"), 0o700)).To(Succeed())
		for _, fixture := range fixtures {
			body, err := os.ReadFile(filepath.Join("testdata", "taskitem-fields", fixture+".md"))
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(tasksDir, fixture+".md"), body, 0o600)).To(Succeed())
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

	call := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, bytes.NewBufferString(""))
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	// rows decodes items as raw maps, which is what makes an absent field
	// distinguishable from a field served as its zero value.
	rows := func(path string) ([]map[string]any, int) {
		recorder := call(path)
		if recorder.Code != http.StatusOK {
			return nil, recorder.Code
		}
		var body struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		return body.Items, recorder.Code
	}

	titlesOf := func(items []map[string]any) []string {
		out := make([]string, 0, len(items))
		for _, item := range items {
			title, ok := item["title"].(string)
			Expect(ok).To(BeTrue())
			out = append(out, title)
		}
		return out
	}

	errorCode := func(recorder *httptest.ResponseRecorder) string {
		var body struct {
			Error string `json:"error"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		return body.Error
	}

	BeforeEach(func() {
		ctx = context.Background()
		primary, primaryRoot := newVault(
			"private-personal",
			map[string]string{
				"Alpha":   "status: in_progress\nphase: execution\nrunning: true\nflag: true\n",
				"Bravo":   "status: in_progress\nphase: execution\nrunning: true\n",
				"Charlie": "status: next\nphase: todo\n",
			},
			map[string]string{
				"Goal One":     "status: in_progress\n",
				"Goal Running": "status: in_progress\nrunning: true\n",
			},
			map[string]string{
				"Topic Idle":    "status: in_progress\n",
				"Topic Running": "status: in_progress\nrunning: true\n",
			},
		)
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, primary, newTestStore(), secret, primaryRoot, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	})

	It("serves only the named fields", func() {
		items, code := rows("/api/v1/tasks?fields=title")
		Expect(code).To(Equal(http.StatusOK))
		Expect(items).To(HaveLen(3))
		for _, item := range items {
			Expect(item).To(HaveKey("title"))
			// status is served by the full projection, so its absence here proves
			// the projection is applied rather than merely tolerated.
			Expect(item).NotTo(HaveKey("status"))
		}
	})

	It("serves several named fields", func() {
		items, code := rows("/api/v1/tasks?fields=title,status")
		Expect(code).To(Equal(http.StatusOK))
		for _, item := range items {
			Expect(item).To(HaveKey("title"))
			Expect(item).To(HaveKey("status"))
			Expect(item).NotTo(HaveKey("phase"))
		}
	})

	It("keeps the row set identical under a projection", func() {
		// All three kinds: a projection that dropped rows would be invisible on a
		// task-only probe, and the tick builds one index across all of them.
		for _, path := range []string{"/api/v1/tasks", "/api/v1/goals", "/api/v1/topics"} {
			full, code := rows(path)
			Expect(code).To(Equal(http.StatusOK))
			narrow, code := rows(path + "?fields=title")
			Expect(code).To(Equal(http.StatusOK))
			Expect(titlesOf(narrow)).To(Equal(titlesOf(full)))
		}
	})

	It("refuses a field the list does not serve", func() {
		recorder := call("/api/v1/tasks?fields=nope")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(errorCode(recorder)).To(Equal("unknown_field"))
	})

	It("refuses an empty projection", func() {
		recorder := call("/api/v1/tasks?fields=")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
	})

	It("filters to the running rows", func() {
		items, code := rows("/api/v1/tasks?running=true")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titlesOf(items)).To(ConsistOf("Alpha", "Bravo"))

		items, code = rows("/api/v1/tasks?running=false")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titlesOf(items)).To(ConsistOf("Charlie"))
	})

	It("combines the running filter with a projection", func() {
		items, code := rows("/api/v1/tasks?running=true&fields=title")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titlesOf(items)).To(ConsistOf("Alpha", "Bravo"))
		Expect(items[0]).NotTo(HaveKey("status"))
	})

	It("projects the goal list", func() {
		items, code := rows("/api/v1/goals?fields=title")
		Expect(code).To(Equal(http.StatusOK))
		Expect(items).To(HaveLen(2))
		for _, item := range items {
			Expect(item).To(HaveKey("title"))
			Expect(item).NotTo(HaveKey("status"))
		}
	})

	It("filters the goal list to the running rows", func() {
		items, code := rows("/api/v1/goals?running=true")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titlesOf(items)).To(ConsistOf("Goal Running"))

		items, code = rows("/api/v1/goals?running=false")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titlesOf(items)).To(ConsistOf("Goal One"))
	})

	It("filters the topic list to the running rows", func() {
		items, code := rows("/api/v1/topics?running=true")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titlesOf(items)).To(ConsistOf("Topic Running"))

		items, code = rows("/api/v1/topics?running=false")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titlesOf(items)).To(ConsistOf("Topic Idle"))
	})

	It("combines the running filter with a goal projection", func() {
		items, code := rows("/api/v1/goals?running=true&fields=title")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titlesOf(items)).To(ConsistOf("Goal Running"))
		Expect(items[0]).NotTo(HaveKey("status"))
	})

	It("refuses a field the goal list does not serve", func() {
		recorder := call("/api/v1/goals?fields=nope")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(errorCode(recorder)).To(Equal("unknown_field"))
	})

	It("serves the five fields the unclaimable readers parse locally", func() {
		// The populated page proves the values are projected from frontmatter; the
		// bare page proves they are not defaults. A struct-only change leaves the
		// populated row empty, and a hardcoded value fills the bare row — each
		// failure shows up in exactly one of the two halves below.
		index, root := newVaultFromFixtures("private-personal", "Populated", "Bare")
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		items, code := rows("/api/v1/tasks")
		Expect(code).To(Equal(http.StatusOK))
		byTitle := map[string]map[string]any{}
		for _, item := range items {
			title, ok := item["title"].(string)
			Expect(ok).To(BeTrue())
			byTitle[title] = item
		}

		populated := byTitle["Populated"]
		Expect(populated["target_vault"]).To(Equal("personal"))
		Expect(populated["created_date"]).To(Equal("2026-12-13"))
		Expect(populated["job_started_at"]).To(Equal("2026-12-13T10:38:30Z"))
		Expect(populated["created_by"]).To(Equal("recurring-task-creator"))
		Expect(populated["recurring"]).To(Equal("weekly"))

		bare := byTitle["Bare"]
		Expect(bare["target_vault"]).To(Equal(""))
		Expect(bare["created_by"]).To(Equal(""))
		Expect(bare["recurring"]).To(Equal(""))
		Expect(bare).NotTo(HaveKey("created_date"))
		Expect(bare).NotTo(HaveKey("job_started_at"))
	})

	It("serves the five fields the decisionresolve readers parse locally", func() {
		// The populated page proves the three task-page fields are projected from
		// frontmatter; the bare page proves they are not defaults. task_identifier
		// is the raw frontmatter value, so a page without one serves "" even though
		// its id falls back to the filename slug.
		index, root := newVaultFromFixtures("private-personal", "Populated", "Bare")
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		items, code := rows("/api/v1/tasks")
		Expect(code).To(Equal(http.StatusOK))
		byTitle := map[string]map[string]any{}
		for _, item := range items {
			title, ok := item["title"].(string)
			Expect(ok).To(BeTrue())
			byTitle[title] = item
		}

		populated := byTitle["Populated"]
		Expect(populated["task_identifier"]).To(Equal("11111111-1111-4111-8111-111111111111"))
		Expect(populated["required_decision"]).To(Equal("TDR 2026-12-01 - Example Decision"))
		Expect(populated["wide_reach_decision"]).To(Equal("pending"))

		bare := byTitle["Bare"]
		Expect(bare["task_identifier"]).To(Equal(""))
		Expect(bare["required_decision"]).To(Equal(""))
		Expect(bare["wide_reach_decision"]).To(Equal(""))
		// The bare page's id falls back to its filename slug; task_identifier is
		// the raw frontmatter reading and must stay empty.
		Expect(bare["id"]).To(Equal("bare"))
	})
})
