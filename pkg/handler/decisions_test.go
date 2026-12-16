// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// GET /api/v1/decisions/{name} serves one `40 Decisions` record page with its
// frontmatter fields and body separate. The body must be byte-identical to the
// consumer's SplitFrontmatter body — the newline immediately after the closing
// `---` is part of it, because the consumer hashes that exact text.
var _ = Describe("Decision record route", func() {
	const secret = "test-secret"

	var (
		ctx    context.Context
		router http.Handler
	)

	newVault := func(decisions map[string]string) (*vaultapi.Index, string) {
		root := GinkgoT().TempDir()
		tasksDir := filepath.Join(root, "25 Tasks")
		goalsDir := filepath.Join(root, "24 Goals")
		topicsDir := filepath.Join(root, "23 Topics")
		decisionsDir := filepath.Join(root, "40 Decisions")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(decisionsDir, 0o700)).To(Succeed())
		for name, body := range decisions {
			Expect(os.WriteFile(
				filepath.Join(decisionsDir, name+".md"),
				[]byte(body),
				0o600,
			)).To(Succeed())
		}
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		config.TopicsDir = "23 Topics"
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath:    root,
			VaultName:    "private-personal",
			TasksDir:     "25 Tasks",
			GoalsDir:     "24 Goals",
			TopicsDir:    "23 Topics",
			DecisionsDir: "40 Decisions",
		}, fakeMetrics{})
		Expect(index.Build(ctx, storage.NewPageStorage(config))).To(Succeed())
		return index, root
	}

	call := func(name string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(
			http.MethodGet,
			"/api/v1/decisions/"+url.PathEscape(name),
			nil,
		)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("serves the record's typed fields and its byte-exact body", func() {
		index, root := newVault(map[string]string{
			"TDR 2026-12-01 - Example Decision": "---\n" +
				"related_task: vault-api Serves the Five Record Fields decisionresolve Reads\n" +
				"acked_revision: abc123\n" +
				"---\nBody line\n",
		})
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		recorder := call("TDR 2026-12-01 - Example Decision")
		Expect(recorder.Code).To(Equal(http.StatusOK))

		var body map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body["name"]).To(Equal("TDR 2026-12-01 - Example Decision"))
		Expect(body["related_task"]).
			To(Equal("vault-api Serves the Five Record Fields decisionresolve Reads"))
		Expect(body["acked_revision"]).To(Equal("abc123"))
		// The newline immediately after the closing `---` is part of the body.
		Expect(body["body"]).To(Equal("\nBody line\n"))
	})

	It("serves empty strings for a record whose fields are absent", func() {
		index, root := newVault(map[string]string{
			"TDR 2026-12-02 - Empty Record": "---\nstatus: open\n---\nBody\n",
		})
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		recorder := call("TDR 2026-12-02 - Empty Record")
		Expect(recorder.Code).To(Equal(http.StatusOK))

		var body map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body["related_task"]).To(Equal(""))
		Expect(body["acked_revision"]).To(Equal(""))
		Expect(body["body"]).To(Equal("\nBody\n"))
	})

	It("splits a frontmatter value containing --- at the fence, not mid-value", func() {
		// A substring search for the closing fence would split inside the quoted
		// value and serve the rest of the frontmatter as the body. The fence is
		// matched per line, so the body starts after the closing fence line.
		index, root := newVault(map[string]string{
			"TDR 2026-12-04 - Dash In Value": "---\n" +
				"related_task: Alpha\n" +
				"aborted_reason: 'stale --- already shipped'\n" +
				"acked_revision: abc123\n" +
				"---\nBody line\n",
		})
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		recorder := call("TDR 2026-12-04 - Dash In Value")
		Expect(recorder.Code).To(Equal(http.StatusOK))

		var body map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body["related_task"]).To(Equal("Alpha"))
		Expect(body["acked_revision"]).To(Equal("abc123"))
		Expect(body["body"]).To(Equal("\nBody line\n"))
	})

	It("answers 404 for a record that does not exist", func() {
		index, root := newVault(map[string]string{})
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		recorder := call("TDR 2026-12-03 - Missing")
		Expect(recorder.Code).To(Equal(http.StatusNotFound))

		var body map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body["error"]).To(Equal("not_found"))
	})
})
