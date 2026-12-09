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

var _ = Describe("pprof gate", func() {
	var router http.Handler

	BeforeEach(func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		// index.Build walks the configured subdirectories, so they must exist
		// before it runs; a bare temp dir fails with ENOENT on "25 Tasks".
		for _, dir := range []string{"25 Tasks", "24 Goals"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}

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

		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, store, "", root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	})

	// probe issues a request from the given connection remote address. RemoteAddr
	// is set explicitly on every case: httptest.NewRequest defaults it to
	// 192.0.2.1:1234, which is NOT loopback, so an unset field silently exercises
	// only the reject path and a test written that way can never fail.
	probe := func(remoteAddr string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/debug/pprof/", bytes.NewBufferString(""))
		request.RemoteAddr = remoteAddr
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	It("serves the profile index from a loopback address", func() {
		Expect(probe("127.0.0.1:54321").Code).To(Equal(http.StatusOK))
	})

	It("answers 404 to a non-loopback caller", func() {
		Expect(probe("203.0.113.5:54321").Code).To(Equal(http.StatusNotFound))
	})

	It("ignores a forwarded header that claims loopback", func() {
		request := httptest.NewRequest(http.MethodGet, "/debug/pprof/", bytes.NewBufferString(""))
		request.RemoteAddr = "203.0.113.5:54321"
		request.Header.Set("X-Forwarded-For", "127.0.0.1")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusNotFound))
	})
})
