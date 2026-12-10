// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/handler"
)

var _ = Describe("BootGate", func() {
	var gate *handler.BootGate

	serve := func(path string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		gate.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		return recorder
	}

	BeforeEach(func() {
		gate = handler.NewBootGate()
	})

	Context("before the first index is published", func() {
		It("answers /healthz with 200 so the process reads as alive", func() {
			Expect(serve("/healthz").Code).To(Equal(http.StatusOK))
		})

		DescribeTable("answers every other path with 503 starting and Retry-After",
			func(path string) {
				recorder := serve(path)
				Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
				Expect(recorder.Header().Get("Retry-After")).To(Equal("5"))
				Expect(recorder.Header().Get("Content-Type")).To(Equal("application/json"))
				var body map[string]string
				Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
				Expect(body).To(Equal(map[string]string{"status": handler.StartingStatus}))
			},
			Entry("readiness", "/readiness"),
			Entry("task list", "/api/v1/tasks?vault=private-personal"),
			Entry("assignees", "/api/v1/assignees"),
		)
	})

	Context("once opened", func() {
		BeforeEach(func() {
			gate.Open(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusTeapot)
			}))
		})

		It("delegates every path to the real handler", func() {
			Expect(serve("/api/v1/tasks").Code).To(Equal(http.StatusTeapot))
			Expect(serve("/healthz").Code).To(Equal(http.StatusTeapot))
		})
	})
})
