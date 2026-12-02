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

// The board's assignee dropdown must list every assignee, not only the ones on
// the rows the board still caches. These specs pin the wire contract so a
// consumer can build the dropdown from the index without a full task list.
var _ = Describe("GET /api/v1/assignees", func() {
	const secret = "test-secret"

	var (
		ctx    context.Context
		roots  []string
		router http.Handler
	)

	newVault := func(name string, tasks map[string]string) (*vaultapi.Index, string) {
		root, err := os.MkdirTemp("", "vault-api-assignees-"+name)
		Expect(err).To(BeNil())
		tasksDir := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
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
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: name,
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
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

	BeforeEach(func() {
		ctx = context.Background()
		primary, primaryRoot := newVault("private-personal", map[string]string{
			"Alpha":   "status: in_progress\nassignee: alice\n",
			"Bravo":   "status: next\nassignee: bob\n",
			"Charlie": "status: next\n",
			"Echo":    "status: completed\nassignee: carol\n",
		})
		attached, attachedRoot := newVault("seibert-brogrammers", map[string]string{
			"Delta": "status: in_progress\nassignee: alice\n",
		})
		roots = []string{primaryRoot, attachedRoot}
		primary.Attach(attached)

		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, primary, newTestStore(), secret, primaryRoot, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	})

	AfterEach(func() {
		for _, root := range roots {
			Expect(os.RemoveAll(root)).To(Succeed())
		}
	})

	It("lists every distinct assignee across the served vaults, including completed rows", func() {
		recorder := call("/api/v1/assignees")
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())

		var body struct {
			Named         []string `json:"named"`
			HasUnassigned bool     `json:"has_unassigned"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		// carol appears only on a completed row: a cache-derived dropdown would
		// drop her, which is exactly what this endpoint exists to prevent.
		Expect(body.Named).To(Equal([]string{"alice", "bob", "carol"}))
		Expect(body.HasUnassigned).To(BeTrue())
	})

	It("narrows to the requested vaults", func() {
		var body struct {
			Named []string `json:"named"`
		}

		recorder := call("/api/v1/assignees?vault=seibert-brogrammers")
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body.Named).To(Equal([]string{"alice"}))

		recorder = call("/api/v1/assignees?vault=private-personal")
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body.Named).To(Equal([]string{"alice", "bob", "carol"}))

		recorder = call("/api/v1/assignees?vault=")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
	})
})
