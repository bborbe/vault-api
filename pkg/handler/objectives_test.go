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
	"github.com/bborbe/vault-api/pkg/handler"
)

// GET /api/v1/objectives serves each objective page as a typed ObjectiveItem.
var _ = Describe("Objectives route", func() {
	const secret = "test-secret"

	var (
		ctx    context.Context
		router http.Handler
	)

	newVault := func(objectives map[string]string) (*vaultapi.Index, string) {
		root := GinkgoT().TempDir()
		tasksDir := filepath.Join(root, "25 Tasks")
		goalsDir := filepath.Join(root, "24 Goals")
		topicsDir := filepath.Join(root, "23 Topics")
		objectivesDir := filepath.Join(root, "22 Objectives")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(objectivesDir, 0o700)).To(Succeed())
		for name, body := range objectives {
			Expect(os.WriteFile(
				filepath.Join(objectivesDir, name+".md"),
				[]byte(body),
				0o600,
			)).To(Succeed())
		}
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		config.TopicsDir = "23 Topics"
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath:     root,
			VaultName:     "private-personal",
			TasksDir:      "25 Tasks",
			GoalsDir:      "24 Goals",
			TopicsDir:     "23 Topics",
			ObjectivesDir: "22 Objectives",
		}, fakeMetrics{})
		Expect(index.Build(ctx, storage.NewPageStorage(config))).To(Succeed())
		return index, root
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("serves stated_share and the approval fields for each objective page", func() {
		index, root := newVault(map[string]string{
			"Fix Basement Winter Water Ingress 2026Q4": "---\n" +
				"page_type: objective\nstatus: completed\nstated_share: 10.0%\n" +
				"flag: true\nflag_set_by: operator\n---\nBody\n",
		})
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		request := httptest.NewRequest(http.MethodGet, "/api/v1/objectives", nil)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusOK))

		var body struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body.Total).To(Equal(1))
		Expect(body.Items).To(HaveLen(1))
		item := body.Items[0]
		Expect(item["id"]).To(Equal("fix-basement-winter-water-ingress-2026q4"))
		Expect(item["title"]).To(Equal("Fix Basement Winter Water Ingress 2026Q4"))
		Expect(item["stated_share"]).To(Equal("10.0%"))
		Expect(item["status"]).To(Equal("completed"))
		Expect(item["flag"]).To(BeTrue())
		Expect(item["flag_yaml"]).To(BeTrue())
		Expect(item["flag_set_by"]).To(Equal("operator"))
	})
})
