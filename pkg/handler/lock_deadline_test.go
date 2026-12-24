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
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

// slowLockClient answers a lock call after a fixed delay, standing in for a
// git-rest lock push that outlives the server's short WriteTimeout.
type slowLockClient struct {
	delay time.Duration
}

func (s *slowLockClient) TakeLock(
	_ context.Context,
	_ string,
	_ gitrest.LockRequest,
) (gitrest.LockResult, error) {
	time.Sleep(s.delay)
	return gitrest.LockResult{
		LockID:         "lock-1",
		LockValidUntil: "2026-12-25T12:00:00Z",
		Status:         "in_progress",
		Phase:          "planning",
		HeadSHA:        "abc123",
	}, nil
}

func (s *slowLockClient) ReadLock(
	_ context.Context,
	_ string,
) (gitrest.LockState, error) {
	time.Sleep(s.delay)
	return gitrest.LockState{
		LockID:         "lock-1",
		LockValidUntil: "2026-12-25T12:00:00Z",
		LockJob:        "job-1",
		Status:         "in_progress",
		Phase:          "planning",
		HeadSHA:        "abc123",
	}, nil
}

func (s *slowLockClient) ReleaseLock(
	_ context.Context,
	_ string,
	_ string,
) (gitrest.LockReleaseResult, error) {
	time.Sleep(s.delay)
	return gitrest.LockReleaseResult{HeadSHA: "abc123"}, nil
}

// unwrapResponseWriter is a wrapper that forwards ResponseController's Unwrap
// lookup to the server's writer, as a metrics or gate wrapper must.
type unwrapResponseWriter struct {
	http.ResponseWriter
}

func (w *unwrapResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func withUnwrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&unwrapResponseWriter{ResponseWriter: w}, r)
	})
}

var _ = Describe("Lock answer deadline", func() {
	const secret = "test-secret"

	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		index     *vaultapi.Index
		clock     libtime.CurrentDateTime
		client    *slowLockClient
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-lock-deadline")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Alpha.md"),
			[]byte(
				"---\ntask_identifier: task-1\nstatus: in_progress\nphase: planning\n---\nbody\n",
			),
			0o600,
		)).To(Succeed())
		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		Expect(index.Build(ctx, newTestStore())).To(Succeed())
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		client = &slowLockClient{delay: 350 * time.Millisecond}
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	newRouter := func(lock handler.LockDeps) http.Handler {
		return handler.NewHandlerWithLocks(
			ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "test",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil, lock,
		)
	}

	startServer := func(router http.Handler, writeTimeout time.Duration) *httptest.Server {
		server := httptest.NewUnstartedServer(router)
		server.Config.WriteTimeout = writeTimeout
		server.Start()
		return server
	}

	do := func(
		server *httptest.Server,
		method, target, body string,
	) (*http.Response, []byte, error) {
		request, err := http.NewRequest(method, server.URL+target, bytes.NewBufferString(body))
		Expect(err).To(BeNil())
		request.Header.Set("X-Gateway-Secret", secret)
		request.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		raw, readErr := io.ReadAll(resp.Body)
		return resp, raw, readErr
	}

	const takeBody = `{"lock_cluster":"nukedev","lock_job":"job-1","lock_id":"lock-1",` +
		`"lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1"]}`

	It("cuts a slow lock answer without the deadline extension", func() {
		server := startServer(
			newRouter(handler.LockDeps{Enabled: true, Client: client, Timeout: 0}),
			150*time.Millisecond,
		)
		defer server.Close()
		resp, _, err := do(server, http.MethodPost, "/api/v1/tasks/task-1/lock", takeBody)
		if resp != nil {
			Expect(resp.StatusCode).NotTo(Equal(http.StatusOK))
			return
		}
		Expect(err).To(HaveOccurred())
	})

	DescribeTable("extends the deadline for a slow lock answer",
		func(method, target, body, want string, wrap bool) {
			router := newRouter(handler.LockDeps{
				Enabled: true,
				Client:  client,
				Timeout: 250 * time.Millisecond,
			})
			if wrap {
				router = withUnwrap(router)
			}
			server := startServer(router, 150*time.Millisecond)
			defer server.Close()
			resp, raw, err := do(server, method, target, body)
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(string(raw)).To(ContainSubstring(want))
		},
		Entry("take", http.MethodPost, "/api/v1/tasks/task-1/lock", takeBody, "lock-1", false),
		Entry(
			"release",
			http.MethodDelete,
			"/api/v1/tasks/task-1/lock?lock_id=lock-1",
			"",
			"abc123",
			false,
		),
		Entry(
			"take through an Unwrap wrapper",
			http.MethodPost,
			"/api/v1/tasks/task-1/lock",
			takeBody,
			"lock-1",
			true,
		),
	)
})
