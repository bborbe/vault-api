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

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

var _ = Describe("Folder endpoint", func() {
	const secret = "test-secret"

	var (
		ctx       context.Context
		vaultPath string
		router    http.Handler
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-folders")
		Expect(err).NotTo(HaveOccurred())

		for _, name := range []string{"21 Themes", "22 Objectives", "24 Goals", "25 Tasks"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, name), 0o700)).To(Succeed())
		}

		links := vaultapi.NewLinkRegistry(vaultapi.NewLinkIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "private-personal",
		}))
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "private-personal",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		Expect(index.Build(ctx, newTestStore())).To(Succeed())

		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "private-personal",
			&fakeWriter{}, libtime.NewCurrentDateTime(), &recordingPublisher{},
			&fakeRefClient{}, links,
		)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	call := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, bytes.NewBuffer(nil))
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	Describe("GET /api/v1/folders", func() {
		It("returns the hierarchy folders partitioned by category", func() {
			recorder := call("/api/v1/folders")
			Expect(recorder.Code).To(Equal(http.StatusOK))

			var body struct {
				Vault      string   `json:"vault"`
				Folders    []string `json:"folders"`
				Themes     []string `json:"themes"`
				Objectives []string `json:"objectives"`
				Goals      []string `json:"goals"`
				Tasks      []string `json:"tasks"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.Vault).To(Equal("private-personal"))
			Expect(body.Folders).To(Equal([]string{
				"21 Themes", "22 Objectives", "24 Goals", "25 Tasks",
			}))
			Expect(body.Goals).To(Equal([]string{"24 Goals"}))
			Expect(body.Tasks).To(Equal([]string{"25 Tasks"}))
		})

		It("returns 404 for an unknown vault", func() {
			recorder := call("/api/v1/folders?vault=unknown-vault")
			Expect(recorder.Code).To(Equal(http.StatusNotFound))
		})
	})
})
