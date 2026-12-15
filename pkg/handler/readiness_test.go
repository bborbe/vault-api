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

// GET /readiness used to answer the primary vault's state only: in multi-vault
// mode an attached vault whose build is failing appeared by name in
// unavailable_vaults with no reason and no state fields of its own. The ?vault=
// scope answers one named vault's own readiness so a caller can tell a failing
// attached vault from a ready one.
var _ = Describe("Readiness per vault", func() {
	const secret = "test-secret"

	var (
		ctx     context.Context
		roots   []string
		primary *vaultapi.Index
		router  http.Handler
	)

	newVault := func(name, task string) (*vaultapi.Index, string) {
		root, err := os.MkdirTemp("", "vault-api-readiness-"+name)
		Expect(err).To(BeNil())
		tasks := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasks, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasks, task+".md"),
			[]byte("---\nstatus: in_progress\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())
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

	readiness := func(path string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		return recorder
	}

	BeforeEach(func() {
		ctx = context.Background()
		var primaryRoot, healthyRoot string
		primary, primaryRoot = newVault("private-personal", "Primary Task")
		healthy, healthyRoot := newVault("seibert-brogrammers", "Attached Task")
		roots = []string{primaryRoot, healthyRoot}

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		broken := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: filepath.Join(os.TempDir(), "vault-api-readiness-missing"),
			VaultName: "seibert-personal",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		Expect(broken.Build(ctx, storage.NewPageStorage(storageConfig))).NotTo(Succeed())
		primary.Attach(healthy, broken)

		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 15, 12, 0, 0, 0, time.UTC))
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

	It("answers the primary vault's readiness when no vault is named", func() {
		recorder := readiness("/readiness")
		Expect(recorder.Code).To(Equal(http.StatusOK))
		var body vaultapi.Readiness
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body.Vault).To(Equal("private-personal"))
		Expect(body.Ready).To(BeTrue())
		Expect(body.UnavailableVaults).To(ContainElement("seibert-personal"))
	})

	It("reports a named attached vault's own readiness state", func() {
		healthy := readiness("/readiness?vault=seibert-brogrammers")
		Expect(healthy.Code).To(Equal(http.StatusOK))
		var healthyBody vaultapi.Readiness
		Expect(json.Unmarshal(healthy.Body.Bytes(), &healthyBody)).To(Succeed())
		Expect(healthyBody.Vault).To(Equal("seibert-brogrammers"))
		Expect(healthyBody.Ready).To(BeTrue())

		failing := readiness("/readiness?vault=seibert-personal")
		Expect(failing.Code).To(Equal(http.StatusServiceUnavailable))
		var failingBody vaultapi.Readiness
		Expect(json.Unmarshal(failing.Body.Bytes(), &failingBody)).To(Succeed())
		Expect(failingBody.Vault).To(Equal("seibert-personal"))
		Expect(failingBody.Ready).To(BeFalse())

		// The two bodies differ in a readiness-state field, not just in the vault
		// name they echo: the failing vault is not-ready while the healthy one is.
		Expect(failingBody.Ready).NotTo(Equal(healthyBody.Ready))
	})

	It("answers the primary vault's own body for ?vault=<primary>", func() {
		named := readiness("/readiness?vault=private-personal")
		Expect(named.Code).To(Equal(http.StatusOK))
		var namedBody vaultapi.Readiness
		Expect(json.Unmarshal(named.Body.Bytes(), &namedBody)).To(Succeed())
		Expect(namedBody.Vault).To(Equal("private-personal"))
		Expect(namedBody.Ready).To(BeTrue())
	})

	It("answers 404 for a vault this instance does not serve", func() {
		recorder := readiness("/readiness?vault=nope")
		Expect(recorder.Code).To(Equal(http.StatusNotFound))
		var body map[string]string
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body).To(Equal(map[string]string{"error": "unknown_vault", "vault": "nope"}))
	})

	DescribeTable("refuses a malformed vault parameter",
		func(path string) {
			recorder := readiness(path)
			Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		},
		Entry("empty", "/readiness?vault="),
		Entry("repeated", "/readiness?vault=private-personal&vault=seibert-brogrammers"),
		Entry("comma-separated", "/readiness?vault=private-personal,seibert-brogrammers"),
	)

	It("refuses an unknown query parameter", func() {
		recorder := readiness("/readiness?vaults=private-personal")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		var body map[string]string
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body["error"]).To(Equal("unknown_filter"))
	})
})
