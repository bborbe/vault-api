// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

// slowRefClient answers each claim-ref call after a fixed delay, standing in for
// a git-rest claim push that outlives a short server WriteTimeout.
type slowRefClient struct {
	delay time.Duration
}

func (s *slowRefClient) PutClaimRef(
	_ context.Context,
	key string,
	_ gitrest.ClaimRefRequest,
) (gitrest.ClaimRef, error) {
	time.Sleep(s.delay)
	return gitrest.ClaimRef{Ref: "refs/" + key, SHA: "sha-from-git-rest"}, nil
}

func (s *slowRefClient) ListClaimRefs(
	_ context.Context,
	_ string,
) ([]gitrest.ClaimRef, error) {
	time.Sleep(s.delay)
	return nil, nil
}

func (s *slowRefClient) DeleteClaimRef(_ context.Context, _ string, _ string) error {
	time.Sleep(s.delay)
	return nil
}

var _ = Describe("Claim answer deadline", func() {
	taskScope := func(_ *http.Request) (handler.ClaimScope, bool) {
		return handler.NewClaimScope("task", "task-1", "claims/task/task-1"), true
	}

	newRouter := func(refs gitrest.RefClient) http.Handler {
		deps := handler.ClaimDeps{Refs: refs, Clock: libtime.NewCurrentDateTime()}
		r := mux.NewRouter()
		api := r.PathPrefix("/api/v1").Subrouter()
		api.Path("/tasks/{id}/claim").Methods(http.MethodPost).
			HandlerFunc(handler.AcquireClaimHandler(deps, taskScope))
		api.Path("/tasks/{id}/claim").Methods(http.MethodGet).
			HandlerFunc(handler.ReadClaimHandler(deps, taskScope))
		return r
	}

	startServer := func(router http.Handler, writeTimeout time.Duration) *httptest.Server {
		server := httptest.NewUnstartedServer(router)
		server.Config.WriteTimeout = writeTimeout
		server.Start()
		return server
	}

	do := func(server *httptest.Server, method string) (*http.Response, []byte, error) {
		var body *bytes.Buffer
		if method == http.MethodPost {
			body = bytes.NewBufferString(`{"holder":"nukedev","ttl_seconds":300}`)
		} else {
			body = bytes.NewBuffer(nil)
		}
		request, err := http.NewRequest(
			method,
			server.URL+"/api/v1/tasks/task-1/claim",
			body,
		)
		Expect(err).To(BeNil())
		request.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		raw, readErr := io.ReadAll(resp.Body)
		return resp, raw, readErr
	}

	It("extends the write deadline so a slow claim write still answers", func() {
		server := startServer(
			newRouter(&slowRefClient{delay: 120 * time.Millisecond}),
			150*time.Millisecond,
		)
		defer server.Close()
		resp, raw, err := do(server, http.MethodPost)
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusCreated))
		Expect(string(raw)).To(ContainSubstring("sha-from-git-rest"))
	})

	It("cuts a slow claim read, which does not extend the deadline", func() {
		server := startServer(
			newRouter(&slowRefClient{delay: 240 * time.Millisecond}),
			150*time.Millisecond,
		)
		defer server.Close()
		resp, _, err := do(server, http.MethodGet)
		if resp != nil {
			Expect(resp.StatusCode).NotTo(Equal(http.StatusOK))
			return
		}
		Expect(err).To(HaveOccurred())
	})
})
