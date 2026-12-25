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
	"os/exec"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

var _ = Describe("Archive handler reads", func() {
	const secret = "test-secret"
	const build = "v1.2.3+archive-handler"

	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		cfg       vaultapi.Config
		store     storage.PageStorage
	)

	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", vaultPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
	}

	writePage := func(rel, content string) {
		full := filepath.Join(vaultPath, filepath.FromSlash(rel))
		Expect(os.MkdirAll(filepath.Dir(full), 0o700)).To(Succeed())
		Expect(os.WriteFile(full, []byte(content), 0o600)).To(Succeed())
	}

	router := func(index *vaultapi.Index) http.Handler {
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 10, 25, 12, 0, 0, 0, time.UTC))
		return handler.NewHandler(
			ctx, index, store, secret, vaultPath, "25 Tasks", "test",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	}

	get := func(router http.Handler, path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-archive-handler")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		for _, dir := range []string{"25 Tasks", "24 Goals"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o700)).To(Succeed())
		}
		git("init", "-q")
		git("config", "user.email", "test@example.com")
		git("config", "user.name", "test")

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = storage.NewPageStorage(storageConfig)
		cfg = vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}
	})

	It("answers 200 for an archived title after a snapshot warm start", func() {
		writePage("25 Tasks/archive/2026/12/01/Gamma.md",
			"---\ntask_identifier: task-gamma\nstatus: completed\n---\n\nArchived body\n")
		git("add", "-A")
		git("commit", "-q", "-m", "seed archived")

		built := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(built.Build(ctx, store)).To(Succeed())
		snap, _, ok := built.ExportSnapshot(build, time.Now())
		Expect(ok).To(BeTrue())

		warm := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		_, err := warm.WarmStart(ctx, store, snap, build)
		Expect(err).NotTo(HaveOccurred())
		Expect(warm.ArchiveState()).To(Equal(vaultapi.ArchiveReady))

		recorder := get(router(warm), "/api/v1/tasks/Gamma")
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		var body map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body["title"]).To(Equal("Gamma"))
		Expect(body["error"]).To(BeNil())
	})

	It("answers 200 for an archived title after a changed-set refresh", func() {
		writePage("25 Tasks/Gamma.md",
			"---\ntask_identifier: task-gamma\nstatus: completed\n---\n\nArchived body\n")
		git("add", "-A")
		git("commit", "-q", "-m", "seed live")

		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(os.MkdirAll(
			filepath.Join(tasksDir, "archive", "2026", "12", "01"),
			0o700,
		)).To(Succeed())
		Expect(os.Rename(
			filepath.Join(tasksDir, "Gamma.md"),
			filepath.Join(tasksDir, "archive", "2026", "12", "01", "Gamma.md"),
		)).To(Succeed())
		git("add", "-A")
		git("commit", "-q", "-m", "archive gamma")

		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())

		recorder := get(router(index), "/api/v1/tasks/Gamma")
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		var body map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body["title"]).To(Equal("Gamma"))
	})
})
