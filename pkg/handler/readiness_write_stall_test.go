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
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

var _ = Describe("Readiness write-stall signal", func() {
	const secret = "test-secret"

	It("keeps /readiness 200 through a sustained write stall and reports it in the body", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(root, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(root, "25 Tasks", "Alpha.md"),
			[]byte("---\nstatus: in_progress\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())

		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		store := storage.NewPageStorage(config)
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: "private-personal",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		Expect(index.Build(ctx, store)).To(Succeed())

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		health := gitrest.NewHealthWithClock(func() time.Time { return now })
		index.SetWriteHealth(health)

		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 22, 12, 0, 0, 0, time.UTC))
		router := handler.NewHandler(
			ctx, index, store, secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		call := func() (*httptest.ResponseRecorder, struct {
			Ready            bool   `json:"ready"`
			WriteStall       bool   `json:"write_stall"`
			WriteStallReason string `json:"write_stall_reason"`
		}) {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readiness", nil))
			var body struct {
				Ready            bool   `json:"ready"`
				WriteStall       bool   `json:"write_stall"`
				WriteStallReason string `json:"write_stall_reason"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			return recorder, body
		}

		recorder, body := call()
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(body.Ready).To(BeTrue())
		Expect(body.WriteStall).To(BeFalse())

		// One slow call is not a sustained stall.
		health.Record("put claim ref", 10*time.Second, nil)
		recorder, body = call()
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(body.Ready).To(BeTrue())
		Expect(body.WriteStall).To(BeFalse())

		// A sustained stall is reported in the body while /readiness stays 200,
		// so the only replica is not drained from its Service endpoints.
		for i := 1; i < gitrest.DefaultWriteStallMinStalls; i++ {
			health.Record("put claim ref", 10*time.Second, nil)
		}
		recorder, body = call()
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(body.Ready).To(BeTrue())
		Expect(body.WriteStall).To(BeTrue())
		Expect(body.WriteStallReason).To(ContainSubstring("put claim ref"))

		// Control run: the stall window expires and the signal clears.
		now = now.Add(gitrest.DefaultWriteStallWindow + time.Second)
		recorder, body = call()
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(body.Ready).To(BeTrue())
		Expect(body.WriteStall).To(BeFalse())
		Expect(body.WriteStallReason).To(BeEmpty())
	})
})
