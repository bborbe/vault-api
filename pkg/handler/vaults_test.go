// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

// GET /api/v1/vaults is the read claude-wrapper makes instead of shelling
// `vault-cli config list`. These specs pin the two properties that make it a
// safe replacement: it answers an error rather than an empty list when the
// config was never loaded, and it follows the configured set in both
// directions (a vault added appears, one removed disappears).
var _ = Describe("Vault list", func() {
	const secret = "test-secret"

	It("serves the configured vaults and reflects a config change in both directions", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		store := storage.NewPageStorage(storage.DefaultConfig())
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: "private-personal",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		clock := libtime.NewCurrentDateTime()
		router := handler.NewHandler(
			ctx, index, store, secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		call := func() *httptest.ResponseRecorder {
			request := httptest.NewRequest(http.MethodGet, "/api/v1/vaults", nil)
			request.Header.Set("X-Gateway-Secret", secret)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			return recorder
		}
		decode := func(recorder *httptest.ResponseRecorder) (int, []string) {
			var body struct {
				Items []vaultapi.VaultInfo `json:"items"`
				Total int                  `json:"total"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.Total).To(Equal(len(body.Items)))
			names := make([]string, 0, len(body.Items))
			for _, vault := range body.Items {
				names = append(names, vault.Name)
			}
			return body.Total, names
		}

		By("answering 503 before the list is loaded, never an empty list")
		Expect(call().Code).To(Equal(http.StatusServiceUnavailable))

		By("answering 200 with an empty list when the config declares no vault")
		index.SetConfiguredVaults([]vaultapi.VaultInfo{})
		recorder := call()
		Expect(recorder.Code).To(Equal(http.StatusOK))
		total, names := decode(recorder)
		Expect(total).To(Equal(0))
		Expect(names).To(BeEmpty())

		By("serving every configured vault once the list is set")
		index.SetConfiguredVaults([]vaultapi.VaultInfo{
			{Name: "private-personal", Path: "/vaults/private-personal", TasksDir: "25 Tasks"},
			{Name: "seibert-personal", Path: "/vaults/seibert-personal"},
		})
		recorder = call()
		Expect(recorder.Code).To(Equal(http.StatusOK))
		total, names = decode(recorder)
		Expect(total).To(Equal(2))
		Expect(names).To(ConsistOf("private-personal", "seibert-personal"))

		By("dropping a vault the config no longer declares")
		index.SetConfiguredVaults([]vaultapi.VaultInfo{
			{Name: "private-personal", Path: "/vaults/private-personal", TasksDir: "25 Tasks"},
		})
		recorder = call()
		Expect(recorder.Code).To(Equal(http.StatusOK))
		total, names = decode(recorder)
		Expect(total).To(Equal(1))
		Expect(names).To(ConsistOf("private-personal"))
	})
})
