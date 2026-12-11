// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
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

// The local-write mode end to end through the HTTP surface: a write lands in the
// vault's working tree and the index serves it at once, with no git-rest in the
// path at all.
var _ = Describe("local-write mode", func() {
	const secret = "test-secret"

	var (
		ctx       context.Context
		vaultPath string
		index     *vaultapi.Index
		router    http.Handler
	)

	BeforeEach(func() {
		ctx = context.Background()
		vaultPath = GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())

		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath, VaultName: "test",
			TasksDir: "25 Tasks", GoalsDir: "24 Goals",
		}, fakeMetrics{})
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, time.October, 23, 12, 0, 0, 0, time.UTC))
		writer := vaultapi.NewIndexingWriter(vaultapi.NewLocalFileWriter(vaultPath), index, clock)
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "test",
			writer, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	})

	seed := func(relPath, content string) {
		Expect(
			os.WriteFile(filepath.Join(vaultPath, relPath), []byte(content), 0o600),
		).To(Succeed())
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		Expect(index.Build(ctx, storage.NewPageStorage(config))).To(Succeed())
	}

	call := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		request.Header.Set("X-Gateway-Secret", secret)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	It("lands a task PATCH in the working tree and serves it from the index", func() {
		seed("25 Tasks/Alpha.md",
			"---\nstatus: next\nphase: planning\nassignee: bborbe\ntask_identifier: "+
				taskIdentifier+"\n---\n"+taskBody)

		recorder := call(http.MethodPatch, "/api/v1/tasks/"+taskIdentifier+"/phase",
			`{"phase":"execution"}`)

		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		content, err := os.ReadFile(filepath.Join(vaultPath, "25 Tasks", "Alpha.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(content)).To(ContainSubstring("phase: execution"))
		Expect(string(content)).To(HaveSuffix(taskBody))
		item, found, _ := index.GetTask(taskIdentifier)
		Expect(found).To(BeTrue())
		Expect(item.Phase).To(Equal("execution"))
	})

	It("lands a goal PATCH in the working tree", func() {
		seed("24 Goals/Goal.md",
			"---\nstatus: next\ngoal_identifier: "+goalIdentifier+"\n---\n\nBody\n")

		recorder := call(http.MethodPatch, "/api/v1/goals/"+goalIdentifier,
			`{"status":"in_progress"}`)

		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		content, err := os.ReadFile(filepath.Join(vaultPath, "24 Goals", "Goal.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(content)).To(ContainSubstring("status: in_progress"))
	})
})
