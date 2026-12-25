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
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

// The real Prometheus registry rejects a second NewMetrics in the same process
// because the file-read counter carries no constant labels, so the archive
// specs share one instance and one vault label.
var (
	archiveMetricsOnce sync.Once
	archiveMetricsInst vaultapi.Metrics
	archiveMetricsName string
)

func sharedArchiveMetrics() (vaultapi.Metrics, string) {
	archiveMetricsOnce.Do(func() {
		archiveMetricsName = "archive-metrics-vault"
		archiveMetricsInst = vaultapi.NewMetrics("test", archiveMetricsName)
	})
	return archiveMetricsInst, archiveMetricsName
}

func gatherGaugeValue(name, vault string) float64 {
	families, err := prometheus.DefaultGatherer.Gather()
	Expect(err).To(BeNil())
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "vault" && label.GetValue() == vault {
					return metric.GetGauge().GetValue()
				}
			}
		}
	}
	return -1
}

type archiveFixture struct {
	ctx       context.Context
	vaultPath string
	tasksDir  string
	index     *vaultapi.Index
	writer    *fakeWriter
	router    http.Handler
}

func newArchiveFixture(
	ctx context.Context,
	vaultName string,
	metrics vaultapi.Metrics,
) *archiveFixture {
	vaultPath, err := os.MkdirTemp("", "vault-api-archive-handler")
	Expect(err).To(BeNil())
	tasksDir := filepath.Join(vaultPath, "25 Tasks")
	Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
	Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())

	index := vaultapi.NewIndex(vaultapi.Config{
		VaultPath: vaultPath,
		VaultName: vaultName,
		TasksDir:  "25 Tasks",
		GoalsDir:  "24 Goals",
	}, metrics)
	writer := &fakeWriter{}
	clock := libtime.NewCurrentDateTime()
	clock.SetNow(libtime.NewDateTime(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	router := handler.NewHandler(
		ctx,
		index,
		newTestStore(),
		"test-secret",
		vaultPath,
		"25 Tasks",
		vaultName,
		writer,
		clock,
		&recordingPublisher{},
		&fakeRefClient{},
		nil,
	)
	return &archiveFixture{
		ctx:       ctx,
		vaultPath: vaultPath,
		tasksDir:  tasksDir,
		index:     index,
		writer:    writer,
		router:    router,
	}
}

func (f *archiveFixture) cleanup() {
	Expect(os.RemoveAll(f.vaultPath)).To(Succeed())
}

func (f *archiveFixture) writeLive(name, content string) {
	Expect(os.WriteFile(
		filepath.Join(f.tasksDir, name+".md"), []byte(content), 0o600,
	)).To(Succeed())
}

func (f *archiveFixture) writeArchived(date, name, content string) {
	dir := filepath.Join(f.tasksDir, "archive", filepath.FromSlash(date))
	Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o600)).To(Succeed())
}

func (f *archiveFixture) build() {
	Expect(f.index.Build(f.ctx, newTestStore())).To(Succeed())
}

func (f *archiveFixture) call(method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	request.Header.Set("X-Gateway-Secret", "test-secret")
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	return recorder
}

func (f *archiveFixture) decode(recorder *httptest.ResponseRecorder) map[string]any {
	var body map[string]any
	Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
	return body
}

var _ = Describe("Archived task lookup and list visibility", func() {
	It(
		"serves archived pages by identifier, title and slug and lists only non-terminal ones",
		func() {
			ctx := context.Background()
			metrics, vaultName := sharedArchiveMetrics()
			fixture := newArchiveFixture(ctx, vaultName, metrics)
			defer fixture.cleanup()

			const identifier = "11111111-2222-3333-4444-555555555555"
			fixedTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			fixture.writeLive(
				"Alpha",
				"---\nstatus: completed\ntask_identifier: task-alpha\n---\n\nAlpha\n",
			)
			Expect(os.Chtimes(
				filepath.Join(fixture.tasksDir, "Alpha.md"), fixedTime, fixedTime,
			)).To(Succeed())
			fixture.writeArchived(
				"2026/12/01",
				"Beta",
				"---\ntask_identifier: "+identifier+"\nstatus: completed\n---\n\nBeta\n",
			)
			fixture.build()

			for _, id := range []string{identifier, "Beta", "beta"} {
				recorder := fixture.call(http.MethodGet, "/api/v1/tasks/"+id, "")
				Expect(
					recorder.Code,
				).To(Equal(http.StatusOK), "id=%q body=%s", id, recorder.Body.String())
				body := fixture.decode(recorder)
				Expect(body["id"]).To(Equal(identifier))
				Expect(body["title"]).To(Equal("Beta"))
			}

			list := fixture.call(http.MethodGet, "/api/v1/tasks", "")
			Expect(list.Code).To(Equal(http.StatusOK))
			var listBody struct {
				Items []struct {
					Title string `json:"title"`
				} `json:"items"`
				Total int `json:"total"`
			}
			Expect(json.Unmarshal(list.Body.Bytes(), &listBody)).To(Succeed())
			Expect(listBody.Total).To(Equal(1))
			Expect(listBody.Items).To(HaveLen(1))
			Expect(listBody.Items[0].Title).To(Equal("Alpha"))
			Expect(list.Body.String()).NotTo(ContainSubstring("Beta"))

			completed := fixture.call(http.MethodGet, "/api/v1/tasks?status=completed", "")
			Expect(completed.Code).To(Equal(http.StatusOK))
			Expect(json.Unmarshal(completed.Body.Bytes(), &listBody)).To(Succeed())
			Expect(listBody.Total).To(Equal(1))
			Expect(listBody.Items).To(HaveLen(1))
			Expect(listBody.Items[0].Title).To(Equal("Alpha"))
			Expect(completed.Body.String()).NotTo(ContainSubstring("Beta"))

			// The same vault without the archive folder must serialise identically.
			bare := newArchiveFixture(ctx, vaultName, fakeMetrics{})
			defer bare.cleanup()
			bare.writeLive(
				"Alpha",
				"---\nstatus: completed\ntask_identifier: task-alpha\n---\n\nAlpha\n",
			)
			Expect(os.Chtimes(
				filepath.Join(bare.tasksDir, "Alpha.md"), fixedTime, fixedTime,
			)).To(Succeed())
			bare.build()
			bareList := bare.call(http.MethodGet, "/api/v1/tasks", "")
			Expect(bareList.Code).To(Equal(http.StatusOK))
			// index_age_seconds is a wall-clock reading, so compare the bodies with
			// that one field normalized; every other byte must match.
			Expect(normalizedListBody(list.Body.Bytes())).To(
				Equal(normalizedListBody(bareList.Body.Bytes())),
			)

			fixture.writeArchived(
				"2026/12/01",
				"Delta",
				"---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n",
			)
			fixture.build()

			all := fixture.call(http.MethodGet, "/api/v1/tasks", "")
			Expect(all.Code).To(Equal(http.StatusOK))
			var items struct {
				Items []struct {
					Title string `json:"title"`
					Path  string `json:"path"`
				} `json:"items"`
				Total int `json:"total"`
			}
			Expect(json.Unmarshal(all.Body.Bytes(), &items)).To(Succeed())
			Expect(items.Total).To(Equal(2))
			Expect(items.Items).To(HaveLen(2))
			Expect(items.Items[0].Title).To(Equal("Alpha"))
			Expect(items.Items[1].Title).To(Equal("Delta"))
			Expect(items.Items[1].Path).To(Equal("25 Tasks/archive/2026/12/01/Delta.md"))

			inProgress := fixture.call(http.MethodGet, "/api/v1/tasks?status=in_progress", "")
			Expect(inProgress.Code).To(Equal(http.StatusOK))
			Expect(json.Unmarshal(inProgress.Body.Bytes(), &items)).To(Succeed())
			Expect(items.Total).To(Equal(1))
			Expect(items.Items).To(HaveLen(1))
			Expect(items.Items[0].Title).To(Equal("Delta"))
			Expect(items.Items[0].Path).To(Equal("25 Tasks/archive/2026/12/01/Delta.md"))

			Expect(gatherGaugeValue("vault_api_archive_nonterminal_pages", vaultName)).
				To(Equal(1.0))
		},
	)
})

var _ = Describe("Archived task lookup fail-closed", func() {
	const unknownCreate = `{"title":"Fresh Task","frontmatter":` +
		`{"task_identifier":"fresh-task-1","status":"next"},"body":"Body\n"}`

	It("answers 503 and writes nothing while the archive path is a regular file", func() {
		ctx := context.Background()
		fixture := newArchiveFixture(ctx, "archive-ac2-file", fakeMetrics{})
		defer fixture.cleanup()
		Expect(os.WriteFile(
			filepath.Join(fixture.tasksDir, "archive"),
			[]byte("not a directory"),
			0o600,
		)).To(Succeed())
		fixture.build()

		lookup := fixture.call(http.MethodGet, "/api/v1/tasks/unknown-id", "")
		Expect(lookup.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(fixture.decode(lookup)["error"]).To(Equal("archive_index_unavailable"))

		create := fixture.call(http.MethodPost, "/api/v1/tasks", unknownCreate)
		Expect(create.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(fixture.decode(create)["error"]).To(Equal("archive_index_unavailable"))
		Expect(fixture.writer.calls).To(BeEmpty())

		Expect(os.Remove(filepath.Join(fixture.tasksDir, "archive"))).To(Succeed())
		fixture.build()

		missing := fixture.call(http.MethodGet, "/api/v1/tasks/unknown-id", "")
		Expect(missing.Code).To(Equal(http.StatusNotFound))
		Expect(fixture.decode(missing)["error"]).To(Equal("not_found"))

		created := fixture.call(http.MethodPost, "/api/v1/tasks", unknownCreate)
		Expect(created.Code).To(Equal(http.StatusCreated))
		Expect(fixture.writer.calls).To(HaveLen(1))
	})

	It("answers 503 and writes nothing on a fresh index whose archive scan has not run", func() {
		ctx := context.Background()
		fixture := newArchiveFixture(ctx, "archive-ac2-fresh", fakeMetrics{})
		defer fixture.cleanup()

		lookup := fixture.call(http.MethodGet, "/api/v1/tasks/unknown-id", "")
		Expect(lookup.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(fixture.decode(lookup)["error"]).To(Equal("archive_index_unavailable"))

		create := fixture.call(http.MethodPost, "/api/v1/tasks", unknownCreate)
		Expect(create.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(fixture.decode(create)["error"]).To(Equal("archive_index_unavailable"))
		Expect(fixture.writer.calls).To(BeEmpty())

		fixture.build()

		missing := fixture.call(http.MethodGet, "/api/v1/tasks/unknown-id", "")
		Expect(missing.Code).To(Equal(http.StatusNotFound))

		created := fixture.call(http.MethodPost, "/api/v1/tasks", unknownCreate)
		Expect(created.Code).To(Equal(http.StatusCreated))
		Expect(fixture.writer.calls).To(HaveLen(1))
	})
})

var _ = Describe("Archived unreadable pages", func() {
	It("answers 422 on read and refuses creates naming the archived path", func() {
		ctx := context.Background()
		metrics, vaultName := sharedArchiveMetrics()
		fixture := newArchiveFixture(ctx, vaultName, metrics)
		defer fixture.cleanup()

		const brokenID = "11111111-2222-3333-4444-555555555555"
		fixture.writeArchived(
			"2026/12/01",
			"Broken",
			"---\ntask_identifier: "+brokenID+"\nbad: [unclosed\n---\n\nBroken\n",
		)
		fixture.writeArchived(
			"2026/12/01",
			"Odd",
			"---\nstatus: sideways\n---\n\nOdd\n",
		)
		fixture.build()

		read := fixture.call(http.MethodGet, "/api/v1/tasks/Broken", "")
		Expect(read.Code).To(Equal(http.StatusUnprocessableEntity))
		readBody := fixture.decode(read)
		Expect(readBody["error"]).To(Equal("invalid_frontmatter"))
		Expect(readBody["path"]).To(Equal("25 Tasks/archive/2026/12/01/Broken.md"))

		createByTitle := fixture.call(
			http.MethodPost,
			"/api/v1/tasks",
			`{"title":"Broken","frontmatter":{"status":"next"},"body":"Body\n"}`,
		)
		Expect(createByTitle.Code).To(Equal(http.StatusConflict))
		titleBody := fixture.decode(createByTitle)
		Expect(titleBody["error"]).To(Equal("task_exists"))
		Expect(titleBody["path"]).To(Equal("25 Tasks/archive/2026/12/01/Broken.md"))
		Expect(fixture.writer.calls).To(BeEmpty())

		createByIdentifier := fixture.call(
			http.MethodPost,
			"/api/v1/tasks",
			`{"title":"Other Task","frontmatter":{"task_identifier":"`+brokenID+
				`","status":"next"},"body":"Body\n"}`,
		)
		Expect(createByIdentifier.Code).To(Equal(http.StatusConflict))
		idBody := fixture.decode(createByIdentifier)
		Expect(idBody["error"]).To(Equal("task_exists"))
		Expect(idBody["path"]).To(Equal("25 Tasks/archive/2026/12/01/Broken.md"))
		Expect(fixture.writer.calls).To(BeEmpty())

		list := fixture.call(http.MethodGet, "/api/v1/tasks", "")
		Expect(list.Code).To(Equal(http.StatusOK))
		var listBody struct {
			Warnings int `json:"warnings"`
		}
		Expect(json.Unmarshal(list.Body.Bytes(), &listBody)).To(Succeed())
		Expect(listBody.Warnings).To(Equal(2))

		Expect(gatherGaugeValue("vault_api_archive_unreadable_pages", vaultName)).
			To(Equal(2.0))
	})
})

var _ = Describe("Archived task writes move the page back to the live folder", func() {
	It("moves an archived task back on a PATCH, then a PUT writes the live page", func() {
		ctx := context.Background()
		metrics, vaultName := sharedArchiveMetrics()
		fixture := newArchiveFixture(ctx, vaultName, metrics)
		defer fixture.cleanup()
		fixture.writer.diskRoot = fixture.vaultPath

		content := "---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"
		fixture.writeArchived("2026/12/01", "Beta", content)
		fixture.build()

		patch := fixture.call(http.MethodPatch, "/api/v1/tasks/Beta", `{"assignee":"operator"}`)
		Expect(patch.Code).To(Equal(http.StatusOK))
		patchBody := fixture.decode(patch)
		Expect(patchBody["path"]).To(Equal("25 Tasks/Beta.md"))
		Expect(fixture.writer.calls).To(HaveLen(1))
		Expect(fixture.writer.calls[0].path).To(Equal("25 Tasks/Beta.md"))
		Expect(fixture.writer.deletes).To(Equal(
			[]string{"25 Tasks/archive/2026/12/01/Beta.md"},
		))

		livePath := filepath.Join(fixture.tasksDir, "Beta.md")
		live, err := os.ReadFile(livePath)
		Expect(err).To(BeNil())
		Expect(string(live)).To(ContainSubstring("assignee: operator"))
		archivedPath := filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Beta.md",
		)
		_, err = os.Stat(archivedPath)
		Expect(os.IsNotExist(err)).To(BeTrue())

		put := fixture.call(http.MethodPut, "/api/v1/tasks/Beta/content", `{"body":"changed\n"}`)
		Expect(put.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(put)["path"]).To(Equal("25 Tasks/Beta.md"))
		live, err = os.ReadFile(livePath)
		Expect(err).To(BeNil())
		Expect(string(live)).To(ContainSubstring("changed"))
	})
})

var _ = Describe("Archived task list caching and write guards", func() {
	It("keeps archived rows in the cached list when the first request is cancelled", func() {
		ctx := context.Background()
		metrics, vaultName := sharedArchiveMetrics()
		fixture := newArchiveFixture(ctx, vaultName, metrics)
		defer fixture.cleanup()

		fixture.writeArchived(
			"2026/12/01",
			"Delta",
			"---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n",
		)
		fixture.build()

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		request := httptest.NewRequest(http.MethodGet, "/api/v1/tasks", nil)
		request.Header.Set("X-Gateway-Secret", "test-secret")
		fixture.router.ServeHTTP(httptest.NewRecorder(), request.WithContext(cancelled))

		list := fixture.call(http.MethodGet, "/api/v1/tasks", "")
		Expect(list.Code).To(Equal(http.StatusOK))
		Expect(list.Body.String()).To(ContainSubstring("Delta"))
	})

	It(
		"answers 200 with the gap named instead of caching a list with a failed archived row read",
		func() {
			ctx := context.Background()
			metrics, vaultName := sharedArchiveMetrics()
			fixture := newArchiveFixture(ctx, vaultName, metrics)
			defer fixture.cleanup()

			content := "---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n"
			fixture.writeArchived("2026/12/01", "Delta", content)
			fixture.build()
			archivedPath := filepath.Join(
				fixture.tasksDir, "archive", "2026", "12", "01", "Delta.md",
			)
			Expect(os.Remove(archivedPath)).To(Succeed())

			first := fixture.call(http.MethodGet, "/api/v1/tasks", "")
			Expect(first.Code).To(Equal(http.StatusOK))
			Expect(first.Body.String()).To(ContainSubstring("archived page could not be read"))

			Expect(os.WriteFile(archivedPath, []byte(content), 0o600)).To(Succeed())
			// The gap result is cached per archive generation; an archive change
			// (here a rebuild) bumps it and the next list carries the row again.
			fixture.build()
			second := fixture.call(http.MethodGet, "/api/v1/tasks", "")
			Expect(second.Code).To(Equal(http.StatusOK))
			var list struct {
				Items []struct {
					Title string `json:"title"`
				} `json:"items"`
			}
			Expect(json.Unmarshal(second.Body.Bytes(), &list)).To(Succeed())
			Expect(list.Items).To(HaveLen(1))
			Expect(list.Items[0].Title).To(Equal("Delta"))
			Expect(second.Body.String()).NotTo(ContainSubstring("archived page could not be read"))
		},
	)

	It("refuses a readdress to an identifier an archived page holds", func() {
		ctx := context.Background()
		metrics, vaultName := sharedArchiveMetrics()
		fixture := newArchiveFixture(ctx, vaultName, metrics)
		defer fixture.cleanup()

		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n",
		)
		fixture.writeArchived(
			"2026/12/01",
			"Beta",
			"---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n",
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks/Alpha/readdress", `{"task_identifier":"task-beta"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		body := fixture.decode(recorder)
		Expect(body["error"]).To(Equal("task_exists"))
		Expect(body["path"]).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
		Expect(fixture.writer.calls).To(BeEmpty())
	})

	It(
		"does not refuse a create whose title appears only in an unreadable archived page body",
		func() {
			ctx := context.Background()
			metrics, vaultName := sharedArchiveMetrics()
			fixture := newArchiveFixture(ctx, vaultName, metrics)
			defer fixture.cleanup()

			fixture.writeArchived(
				"2026/12/01",
				"Broken",
				"---\nbad: [unclosed\n---\nBodyOnlyTitle\n",
			)
			fixture.build()

			recorder := fixture.call(
				http.MethodPost,
				"/api/v1/tasks",
				`{"title":"BodyOnlyTitle","frontmatter":{"status":"next"},"body":"Body\n"}`,
			)
			Expect(recorder.Code).To(Equal(http.StatusCreated))
		},
	)

	It(
		"answers the live occupant while the archive is unavailable (a regular file at the archive path)",
		func() {
			ctx := context.Background()
			metrics, vaultName := sharedArchiveMetrics()
			fixture := newArchiveFixture(ctx, vaultName, metrics)
			defer fixture.cleanup()

			fixture.writeLive(
				"Alpha",
				"---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n",
			)
			Expect(os.WriteFile(
				filepath.Join(fixture.tasksDir, "archive"), []byte("x"), 0o600,
			)).To(Succeed())
			fixture.build()

			recorder := fixture.call(
				http.MethodPost,
				"/api/v1/tasks",
				`{"title":"Alpha","frontmatter":{"status":"next"},"body":"Body\n"}`,
			)
			Expect(recorder.Code).To(Equal(http.StatusConflict))
			body := fixture.decode(recorder)
			Expect(body["error"]).To(Equal("task_exists"))
			Expect(body["path"]).To(Equal("25 Tasks/Alpha.md"))
		},
	)
})

var _ = Describe("Archive not ready blocks every identifier write", func() {
	It("answers 503 on create, reopen and readdress while the archive is not ready", func() {
		ctx := context.Background()
		metrics, vaultName := sharedArchiveMetrics()
		fixture := newArchiveFixture(ctx, vaultName, metrics)
		defer fixture.cleanup()

		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n",
		)
		fixture.writeLive(
			"Terminal",
			"---\ntask_identifier: task-terminal\nstatus: completed\n---\n\nDone\n",
		)
		Expect(os.WriteFile(
			filepath.Join(fixture.tasksDir, "archive"), []byte("x"), 0o600,
		)).To(Succeed())
		fixture.build()
		Expect(fixture.index.ArchiveState()).To(Equal(vaultapi.ArchiveUnavailable))

		create := fixture.call(
			http.MethodPost,
			"/api/v1/tasks",
			`{"title":"Fresh Task","frontmatter":{"status":"next"},"body":"Body\n"}`,
		)
		reopen := fixture.call(
			http.MethodPost,
			"/api/v1/tasks",
			`{"title":"Terminal","reopen":"terminal",`+
				`"frontmatter":{"task_identifier":"task-terminal-2","status":"in_progress"},`+
				`"body":"Reopened\n"}`,
		)
		readdress := fixture.call(
			http.MethodPost,
			"/api/v1/tasks/Alpha/readdress",
			`{"task_identifier":"task-alpha-2"}`,
		)
		for name, recorder := range map[string]*httptest.ResponseRecorder{
			"create":    create,
			"reopen":    reopen,
			"readdress": readdress,
		} {
			Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable), name)
			Expect(fixture.decode(recorder)["error"]).To(
				Equal("archive_index_unavailable"), name,
			)
		}
		Expect(fixture.writer.calls).To(BeEmpty())

		// PUT content and a PATCH of an ordinary field do not write a
		// task_identifier, so the archive guard does not block them.
		put := fixture.call(http.MethodPut, "/api/v1/tasks/Alpha/content", `{"body":"new body\n"}`)
		Expect(put.Code).To(Equal(http.StatusOK))
		patch := fixture.call(
			http.MethodPatch, "/api/v1/tasks/Alpha", `{"assignee":"operator"}`,
		)
		Expect(patch.Code).To(Equal(http.StatusOK))
	})

	It("answers 503 when the fresh rebuild cannot build the archived rows", func() {
		ctx := context.Background()
		metrics, vaultName := sharedArchiveMetrics()
		fixture := newArchiveFixture(ctx, vaultName, metrics)
		defer fixture.cleanup()

		fixture.writeArchived(
			"2026/12/01",
			"Delta",
			"---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n",
		)
		fixture.build()

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		request := httptest.NewRequest(http.MethodGet, "/api/v1/tasks?fresh=1", nil)
		request.Header.Set("X-Gateway-Secret", "test-secret")
		recorder := httptest.NewRecorder()
		fixture.router.ServeHTTP(recorder, request.WithContext(cancelled))
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(fixture.decode(recorder)["error"]).To(Equal("index_not_fresh"))
	})
})

// normalizedListBody decodes a list body and replaces the wall-clock
// index_age_seconds with a fixed value, so two responses built at different
// instants can still be compared byte-for-byte on everything else.
func normalizedListBody(body []byte) string {
	var decoded map[string]any
	Expect(json.Unmarshal(body, &decoded)).To(Succeed())
	delete(decoded, "index_age_seconds")
	normalized, err := json.Marshal(decoded)
	Expect(err).NotTo(HaveOccurred())
	return string(normalized)
}

func newAttachedArchiveRouter(
	ctx context.Context,
	metrics vaultapi.Metrics,
	attachedSetup func(attachedRoot string),
) (http.Handler, *fakeWriter, []string) {
	primaryRoot, err := os.MkdirTemp("", "vault-api-att-primary")
	Expect(err).To(BeNil())
	attachedRoot, err := os.MkdirTemp("", "vault-api-att-attached")
	Expect(err).To(BeNil())
	roots := []string{primaryRoot, attachedRoot}
	for _, root := range roots {
		Expect(os.MkdirAll(filepath.Join(root, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
	}
	Expect(os.WriteFile(
		filepath.Join(primaryRoot, "25 Tasks", "Alpha.md"),
		[]byte("---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n"),
		0o600,
	)).To(Succeed())
	attachedSetup(attachedRoot)

	primary := vaultapi.NewIndex(vaultapi.Config{
		VaultPath: primaryRoot,
		VaultName: "primary",
		TasksDir:  "25 Tasks",
		GoalsDir:  "24 Goals",
	}, metrics)
	attached := vaultapi.NewIndex(vaultapi.Config{
		VaultPath: attachedRoot,
		VaultName: "attached",
		TasksDir:  "25 Tasks",
		GoalsDir:  "24 Goals",
	}, vaultapi.NewNoopMetrics())
	Expect(primary.Build(ctx, newTestStore())).To(Succeed())
	Expect(attached.Build(ctx, newTestStore())).To(Succeed())
	primary.Attach(attached)
	primary.SetAttachedWriters(map[string]gitrest.Client{
		"attached": vaultapi.NewLocalFileWriter(attachedRoot),
	})
	clock := libtime.NewCurrentDateTime()
	clock.SetNow(libtime.NewDateTime(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	writer := &fakeWriter{}
	router := handler.NewHandler(
		ctx, primary, newTestStore(), "test-secret", primaryRoot, "25 Tasks", "primary",
		writer, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
	)
	return router, writer, roots
}

func serveAttached(
	router http.Handler,
	method, path, body string,
) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	request.Header.Set("X-Gateway-Secret", "test-secret")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

var _ = Describe("Attached vault archive readiness", func() {
	It("checks the target vault's archive readiness on readdress", func() {
		ctx := context.Background()
		metrics, _ := sharedArchiveMetrics()
		router, writer, roots := newAttachedArchiveRouter(
			ctx, metrics, func(attachedRoot string) {
				Expect(os.WriteFile(
					filepath.Join(attachedRoot, "25 Tasks", "Beta.md"),
					[]byte("---\ntask_identifier: task-beta\nstatus: in_progress\n---\n\nBeta\n"),
					0o600,
				)).To(Succeed())
				Expect(os.WriteFile(
					filepath.Join(attachedRoot, "25 Tasks", "archive"), []byte("x"), 0o600,
				)).To(Succeed())
			},
		)
		DeferCleanup(func() {
			for _, root := range roots {
				_ = os.RemoveAll(root)
			}
		})

		recorder := serveAttached(
			router, http.MethodPost,
			"/api/v1/tasks/task-beta/readdress?vault=attached",
			`{"task_identifier":"task-beta-2"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		var body map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body["error"]).To(Equal("archive_index_unavailable"))
		Expect(writer.calls).To(BeEmpty())
	})

	It(
		"lets a readdress in an attached vault through when the attached archive is ready and the primary has no archive folder",
		func() {
			ctx := context.Background()
			metrics, _ := sharedArchiveMetrics()
			router, writer, roots := newAttachedArchiveRouter(
				ctx, metrics, func(attachedRoot string) {
					Expect(os.MkdirAll(
						filepath.Join(
							attachedRoot,
							"25 Tasks",
							"archive",
							"2026",
							"12",
							"01",
						),
						0o700,
					)).To(Succeed())
					Expect(os.WriteFile(
						filepath.Join(attachedRoot, "25 Tasks", "Beta.md"),
						[]byte(
							"---\ntask_identifier: task-beta\nstatus: in_progress\n---\n\nBeta\n",
						),
						0o600,
					)).To(Succeed())
				},
			)
			DeferCleanup(func() {
				for _, root := range roots {
					_ = os.RemoveAll(root)
				}
			})

			recorder := serveAttached(
				router, http.MethodPost,
				"/api/v1/tasks/task-beta/readdress?vault=attached",
				`{"task_identifier":"task-beta-2"}`,
			)
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(writer.calls).To(BeEmpty())
			rewritten, err := os.ReadFile(filepath.Join(roots[1], "25 Tasks", "Beta.md"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(rewritten)).To(ContainSubstring("task_identifier: task-beta-2"))
		},
	)
})

var _ = Describe("Attached vault archive lookups", func() {
	It("serves an archived attached page and moves an archived write back to live", func() {
		ctx := context.Background()
		metrics, _ := sharedArchiveMetrics()
		router, writer, roots := newAttachedArchiveRouter(
			ctx, metrics, func(attachedRoot string) {
				dir := filepath.Join(attachedRoot, "25 Tasks", "archive", "2026", "12", "01")
				Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
				Expect(os.WriteFile(
					filepath.Join(dir, "Beta.md"),
					[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"),
					0o600,
				)).To(Succeed())
				Expect(os.WriteFile(
					filepath.Join(dir, "Delta.md"),
					[]byte("---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n"),
					0o600,
				)).To(Succeed())
				Expect(os.WriteFile(
					filepath.Join(dir, "Broken.md"),
					[]byte("---\nbad: [unclosed\n---\n\nBroken\n"),
					0o600,
				)).To(Succeed())
			},
		)
		DeferCleanup(func() {
			for _, root := range roots {
				_ = os.RemoveAll(root)
			}
		})

		read := serveAttached(router, http.MethodGet, "/api/v1/tasks/task-beta", "")
		Expect(read.Code).To(Equal(http.StatusOK))
		var doc map[string]any
		Expect(json.Unmarshal(read.Body.Bytes(), &doc)).To(Succeed())
		Expect(doc["id"]).To(Equal("task-beta"))
		Expect(doc["frontmatter"]).To(HaveKeyWithValue("status", "completed"))
		Expect(doc["body"]).To(Equal("Beta\n"))

		broken := serveAttached(
			router, http.MethodGet, "/api/v1/tasks/Broken?vault=attached", "",
		)
		Expect(broken.Code).To(Equal(http.StatusUnprocessableEntity))
		var brokenBody map[string]any
		Expect(json.Unmarshal(broken.Body.Bytes(), &brokenBody)).To(Succeed())
		Expect(brokenBody["error"]).To(Equal("invalid_frontmatter"))
		Expect(brokenBody["path"]).To(Equal("25 Tasks/archive/2026/12/01/Broken.md"))

		write := serveAttached(
			router, http.MethodPatch, "/api/v1/tasks/task-delta?vault=attached",
			`{"assignee":"operator"}`,
		)
		Expect(write.Code).To(Equal(http.StatusOK))
		var writeBody map[string]any
		Expect(json.Unmarshal(write.Body.Bytes(), &writeBody)).To(Succeed())
		Expect(writeBody["path"]).To(Equal("25 Tasks/Delta.md"))
		Expect(writer.calls).To(BeEmpty())
		live, err := os.ReadFile(filepath.Join(roots[1], "25 Tasks", "Delta.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).To(ContainSubstring("assignee: operator"))
		_, err = os.Stat(filepath.Join(
			roots[1], "25 Tasks", "archive", "2026", "12", "01", "Delta.md",
		))
		Expect(os.IsNotExist(err)).To(BeTrue())

		missing := serveAttached(
			router, http.MethodGet, "/api/v1/tasks/unknown-id?vault=attached", "",
		)
		Expect(missing.Code).To(Equal(http.StatusNotFound))
	})

	It("fails closed on an unknown id while the attached archive is not ready", func() {
		ctx := context.Background()
		metrics, _ := sharedArchiveMetrics()
		router, _, roots := newAttachedArchiveRouter(
			ctx, metrics, func(attachedRoot string) {
				Expect(os.WriteFile(
					filepath.Join(attachedRoot, "25 Tasks", "archive"), []byte("x"), 0o600,
				)).To(Succeed())
			},
		)
		DeferCleanup(func() {
			for _, root := range roots {
				_ = os.RemoveAll(root)
			}
		})

		missing := serveAttached(
			router, http.MethodGet, "/api/v1/tasks/unknown-id?vault=attached", "",
		)
		Expect(missing.Code).To(Equal(http.StatusServiceUnavailable))
		var body map[string]any
		Expect(json.Unmarshal(missing.Body.Bytes(), &body)).To(Succeed())
		Expect(body["error"]).To(Equal("archive_index_unavailable"))
	})

	It(
		"refuses an attached-vault move-back onto an occupied live path and keeps the attached page",
		func() {
			ctx := context.Background()
			metrics, _ := sharedArchiveMetrics()
			const occupant = "---\ntask_identifier: task-other\nstatus: in_progress\n---\n\nOther\n"
			router, _, roots := newAttachedArchiveRouter(
				ctx, metrics, func(attachedRoot string) {
					Expect(os.WriteFile(
						filepath.Join(attachedRoot, "25 Tasks", "Beta.md"),
						[]byte(occupant),
						0o600,
					)).To(Succeed())
					dir := filepath.Join(attachedRoot, "25 Tasks", "archive", "2026", "12", "01")
					Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
					Expect(os.WriteFile(
						filepath.Join(dir, "Beta.md"),
						[]byte(
							"---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n",
						),
						0o600,
					)).To(Succeed())
				},
			)
			DeferCleanup(func() {
				for _, root := range roots {
					_ = os.RemoveAll(root)
				}
			})

			write := serveAttached(
				router, http.MethodPatch, "/api/v1/tasks/task-beta?vault=attached",
				`{"assignee":"operator"}`,
			)
			Expect(write.Code).To(Equal(http.StatusConflict))
			var body map[string]any
			Expect(json.Unmarshal(write.Body.Bytes(), &body)).To(Succeed())
			Expect(body["error"]).To(Equal("task_exists"))
			Expect(body["path"]).To(Equal("25 Tasks/Beta.md"))
			Expect(body["task_identifier"]).To(Equal("task-other"))

			live, err := os.ReadFile(filepath.Join(roots[1], "25 Tasks", "Beta.md"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(live)).To(Equal(occupant))
			_, err = os.Stat(filepath.Join(
				roots[1], "25 Tasks", "archive", "2026", "12", "01", "Beta.md",
			))
			Expect(err).NotTo(HaveOccurred())
			_, err = os.Stat(filepath.Join(roots[0], "25 Tasks", "Beta.md"))
			Expect(os.IsNotExist(err)).To(BeTrue())
		},
	)
})

var _ = Describe("Archived move-back writes and incomplete list answers", func() {
	It("moves an archived task back when answers are patched", func() {
		ctx := context.Background()
		fixture := newArchiveFixture(ctx, "archive-answers-archived", fakeMetrics{})
		defer fixture.cleanup()
		fixture.writer.diskRoot = fixture.vaultPath
		fixture.writeArchived(
			"2026/12/01",
			"Delta",
			"---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n\n"+
				"## Open Questions\n\n- [ ] Which region?\n",
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPatch,
			"/api/v1/tasks/task-delta/answers",
			`{"answers":[{"index":1,"answer":"eu-west-1"}]}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(recorder)["path"]).To(Equal("25 Tasks/Delta.md"))
		live, err := os.ReadFile(filepath.Join(fixture.tasksDir, "Delta.md"))
		Expect(err).To(BeNil())
		Expect(string(live)).To(ContainSubstring("eu-west-1"))
		_, err = os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Delta.md",
		))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("answers 503 before the archived title lookup while the archive is unavailable", func() {
		ctx := context.Background()
		fixture := newArchiveFixture(ctx, "archive-title-unavailable", fakeMetrics{})
		defer fixture.cleanup()
		Expect(os.WriteFile(
			filepath.Join(fixture.tasksDir, "archive"), []byte("x"), 0o600,
		)).To(Succeed())
		fixture.build()
		Expect(os.Remove(filepath.Join(fixture.tasksDir, "archive"))).To(Succeed())
		fixture.writeArchived(
			"2026/12/01",
			"Beta",
			"---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n",
		)
		// An incremental archive upsert populates the table while the failed scan
		// keeps the archive unavailable.
		Expect(vaultapi.ApplyPageChange(
			ctx,
			fixture.index,
			newTestStore(),
			vaultapi.PageChange{
				Name: "Beta",
				Path: "25 Tasks/archive/2026/12/01/Beta.md",
			},
		)).To(BeTrue())

		recorder := fixture.call(
			http.MethodPost,
			"/api/v1/tasks",
			`{"title":"Beta","frontmatter":{"status":"next"},"body":"Body\n"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(fixture.decode(recorder)["error"]).To(Equal("archive_index_unavailable"))
		Expect(fixture.writer.calls).To(BeEmpty())
	})

	It(
		"answers 200 with live rows and the archive gap named while the archive is unavailable",
		func() {
			ctx := context.Background()
			fixture := newArchiveFixture(ctx, "archive-list-unavailable", fakeMetrics{})
			defer fixture.cleanup()
			fixture.writeLive(
				"Alpha",
				"---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n",
			)
			Expect(os.WriteFile(
				filepath.Join(fixture.tasksDir, "archive"), []byte("x"), 0o600,
			)).To(Succeed())
			fixture.build()

			recorder := fixture.call(http.MethodGet, "/api/v1/tasks", "")
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(recorder.Body.String()).To(ContainSubstring("Alpha"))
			Expect(recorder.Body.String()).To(ContainSubstring("archive index unavailable"))
			body := fixture.decode(recorder)
			Expect(body["warnings"]).To(BeNumerically(">=", 1))
			excluded, ok := body["excluded"].([]any)
			Expect(ok).To(BeTrue())
			Expect(excluded).To(ContainElement(ContainElement("archive index unavailable")))

			// An id that is not a live row still fails closed.
			unknown := fixture.call(http.MethodGet, "/api/v1/tasks/unknown-id", "")
			Expect(unknown.Code).To(Equal(http.StatusServiceUnavailable))
			Expect(fixture.decode(unknown)["error"]).To(Equal("archive_index_unavailable"))
		},
	)

	It("answers 200 with live rows and the gap named when an archived row cannot be read", func() {
		ctx := context.Background()
		fixture := newArchiveFixture(ctx, "archive-list-incomplete", fakeMetrics{})
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n",
		)
		fixture.writeArchived(
			"2026/12/01",
			"Delta",
			"---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n",
		)
		fixture.build()
		Expect(os.Remove(
			filepath.Join(fixture.tasksDir, "archive", "2026", "12", "01", "Delta.md"),
		)).To(Succeed())

		recorder := fixture.call(http.MethodGet, "/api/v1/tasks", "")
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(ContainSubstring("Alpha"))
		Expect(recorder.Body.String()).To(ContainSubstring("Delta.md"))
		Expect(recorder.Body.String()).To(ContainSubstring("archived page could not be read"))
		body := fixture.decode(recorder)
		Expect(body["warnings"]).To(BeNumerically(">=", 1))
	})

	It(
		"answers 200 with live rows and the gap named for an attached archive not scanned yet",
		func() {
			ctx := context.Background()
			primaryRoot, err := os.MkdirTemp("", "vault-api-list-notloaded-primary")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(primaryRoot) })
			attachedRoot, err := os.MkdirTemp("", "vault-api-list-notloaded-attached")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(attachedRoot) })
			for _, root := range []string{primaryRoot, attachedRoot} {
				Expect(os.MkdirAll(filepath.Join(root, "25 Tasks"), 0o700)).To(Succeed())
				Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
			}
			Expect(os.WriteFile(
				filepath.Join(primaryRoot, "25 Tasks", "Alpha.md"),
				[]byte("---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n"),
				0o600,
			)).To(Succeed())
			primary := vaultapi.NewIndex(vaultapi.Config{
				VaultPath: primaryRoot,
				VaultName: "primary",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
			}, vaultapi.NewNoopMetrics())
			Expect(primary.Build(ctx, newTestStore())).To(Succeed())
			attached := vaultapi.NewIndex(vaultapi.Config{
				VaultPath: attachedRoot,
				VaultName: "attached",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
			}, vaultapi.NewNoopMetrics())
			primary.Attach(attached)
			clock := libtime.NewCurrentDateTime()
			clock.SetNow(libtime.NewDateTime(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			router := handler.NewHandler(
				ctx, primary, newTestStore(), "test-secret", primaryRoot, "25 Tasks", "primary",
				&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
			)

			recorder := serveAttached(router, http.MethodGet, "/api/v1/tasks", "")
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(recorder.Body.String()).To(ContainSubstring("Alpha"))
			Expect(recorder.Body.String()).To(ContainSubstring("archive not scanned yet"))
		},
	)

	It(
		"answers 200 with the gap named on a live-context fresh read whose attached archived row cannot be read",
		func() {
			ctx := context.Background()
			metrics, _ := sharedArchiveMetrics()
			router, _, roots := newAttachedArchiveRouter(
				ctx, metrics, func(attachedRoot string) {
					dir := filepath.Join(attachedRoot, "25 Tasks", "archive", "2026", "12", "01")
					Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
					Expect(os.WriteFile(
						filepath.Join(dir, "Delta.md"),
						[]byte(
							"---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n",
						),
						0o600,
					)).To(Succeed())
				},
			)
			DeferCleanup(func() {
				for _, root := range roots {
					_ = os.RemoveAll(root)
				}
			})
			Expect(os.Remove(
				filepath.Join(roots[1], "25 Tasks", "archive", "2026", "12", "01", "Delta.md"),
			)).To(Succeed())

			recorder := serveAttached(router, http.MethodGet, "/api/v1/tasks?fresh=1", "")
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(recorder.Body.String()).To(ContainSubstring("Alpha"))
			Expect(recorder.Body.String()).To(ContainSubstring("Delta.md"))
			Expect(recorder.Body.String()).To(ContainSubstring("archived page could not be read"))
		},
	)
})

var _ = Describe("Archived committed read", func() {
	It("serves an archived page from the requested ref", func() {
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-archived-ref")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		runGit := func(args ...string) string {
			cmd := exec.Command("git", append([]string{"-C", vaultPath}, args...)...)
			out, gitErr := cmd.CombinedOutput()
			Expect(gitErr).To(BeNil(), "git %v: %s", args, string(out))
			return strings.TrimSpace(string(out))
		}
		runGit("init", "-q")
		runGit("config", "user.email", "test@example.invalid")
		runGit("config", "user.name", "test")
		archiveDir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		archiveFile := filepath.Join(archiveDir, "Beta.md")
		writeBeta := func(body string) {
			Expect(os.WriteFile(
				archiveFile,
				[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\n"+body+"\n"),
				0o600,
			)).To(Succeed())
		}
		writeBeta("First")
		runGit("add", ".")
		runGit("commit", "-q", "-m", "first")
		first := runGit("rev-parse", "HEAD")
		writeBeta("Second")
		runGit("add", ".")
		runGit("commit", "-q", "-m", "second")

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		router := handler.NewHandler(
			ctx, index, store, "test-secret", vaultPath, "25 Tasks", "test",
			&fakeWriter{}, libtime.NewCurrentDateTime(), &recordingPublisher{},
			&fakeRefClient{}, nil,
		)
		read := func(ref string) (int, map[string]any) {
			request := httptest.NewRequest(
				http.MethodGet, "/api/v1/tasks/task-beta?ref="+ref, nil,
			)
			request.Header.Set("X-Gateway-Secret", "test-secret")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			var body map[string]any
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			return recorder.Code, body
		}

		code, body := read(first)
		Expect(code).To(Equal(http.StatusOK))
		Expect(body["body"]).To(Equal("First\n"))
		code, body = read("HEAD")
		Expect(code).To(Equal(http.StatusOK))
		Expect(body["body"]).To(Equal("Second\n"))

		// A committed read must not need the working-tree copy: with the page
		// removed from disk the ref still answers 200.
		Expect(os.Remove(archiveFile)).To(Succeed())
		code, body = read(first)
		Expect(code).To(Equal(http.StatusOK))
		Expect(body["body"]).To(Equal("First\n"))
	})
})

var _ = Describe("Attached vault archive precedence", func() {
	It(
		"prefers a readable archived entry over an unreadable one in another attached vault",
		func() {
			ctx := context.Background()
			primaryRoot, err := os.MkdirTemp("", "vault-api-precedence-primary")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(primaryRoot) })
			rootA, err := os.MkdirTemp("", "vault-api-precedence-a")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(rootA) })
			rootB, err := os.MkdirTemp("", "vault-api-precedence-b")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(rootB) })
			for _, root := range []string{primaryRoot, rootA, rootB} {
				Expect(os.MkdirAll(filepath.Join(root, "25 Tasks"), 0o700)).To(Succeed())
				Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
			}
			archiveA := filepath.Join(rootA, "25 Tasks", "archive", "2026", "12", "01")
			archiveB := filepath.Join(rootB, "25 Tasks", "archive", "2026", "12", "01")
			Expect(os.MkdirAll(archiveA, 0o700)).To(Succeed())
			Expect(os.MkdirAll(archiveB, 0o700)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(archiveA, "Broken.md"),
				[]byte("---\ntask_identifier: task-shared\nbad: [unclosed\n---\n\nBroken\n"),
				0o600,
			)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(archiveB, "Shared.md"),
				[]byte("---\ntask_identifier: task-shared\nstatus: completed\n---\n\nValid\n"),
				0o600,
			)).To(Succeed())
			primary := vaultapi.NewIndex(vaultapi.Config{
				VaultPath: primaryRoot,
				VaultName: "primary",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
			}, vaultapi.NewNoopMetrics())
			Expect(primary.Build(ctx, newTestStore())).To(Succeed())
			attachedA := vaultapi.NewIndex(vaultapi.Config{
				VaultPath: rootA,
				VaultName: "a",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
			}, vaultapi.NewNoopMetrics())
			Expect(attachedA.Build(ctx, newTestStore())).To(Succeed())
			attachedB := vaultapi.NewIndex(vaultapi.Config{
				VaultPath: rootB,
				VaultName: "b",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
			}, vaultapi.NewNoopMetrics())
			Expect(attachedB.Build(ctx, newTestStore())).To(Succeed())
			primary.Attach(attachedA, attachedB)
			router := handler.NewHandler(
				ctx, primary, newTestStore(), "test-secret", primaryRoot, "25 Tasks", "primary",
				&fakeWriter{}, libtime.NewCurrentDateTime(), &recordingPublisher{},
				&fakeRefClient{}, nil,
			)

			recorder := serveAttached(router, http.MethodGet, "/api/v1/tasks/task-shared", "")
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(recorder.Body.String()).To(ContainSubstring("Valid"))
		},
	)

	It("prefers a valid live row over an invalid one in another attached vault", func() {
		ctx := context.Background()
		primaryRoot, err := os.MkdirTemp("", "vault-api-precedence-live-primary")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(primaryRoot) })
		rootA, err := os.MkdirTemp("", "vault-api-precedence-live-a")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(rootA) })
		rootB, err := os.MkdirTemp("", "vault-api-precedence-live-b")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(rootB) })
		for _, root := range []string{primaryRoot, rootA, rootB} {
			Expect(os.MkdirAll(filepath.Join(root, "25 Tasks"), 0o700)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		}
		Expect(os.WriteFile(
			filepath.Join(rootA, "25 Tasks", "Shared.md"),
			[]byte("---\nbad: [unclosed\n---\n\nBroken\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(rootB, "25 Tasks", "Shared.md"),
			[]byte("---\ntask_identifier: task-shared\nstatus: in_progress\n---\n\nValid\n"),
			0o600,
		)).To(Succeed())
		primary := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: primaryRoot,
			VaultName: "primary",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		Expect(primary.Build(ctx, newTestStore())).To(Succeed())
		attachedA := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: rootA,
			VaultName: "a",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		Expect(attachedA.Build(ctx, newTestStore())).To(Succeed())
		attachedB := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: rootB,
			VaultName: "b",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		Expect(attachedB.Build(ctx, newTestStore())).To(Succeed())
		primary.Attach(attachedA, attachedB)
		router := handler.NewHandler(
			ctx, primary, newTestStore(), "test-secret", primaryRoot, "25 Tasks", "primary",
			&fakeWriter{}, libtime.NewCurrentDateTime(), &recordingPublisher{},
			&fakeRefClient{}, nil,
		)

		recorder := serveAttached(router, http.MethodGet, "/api/v1/tasks/Shared", "")
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(ContainSubstring("Valid"))
	})
})
