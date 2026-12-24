// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/domain"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

// fakeLockClient records the last lock call and returns whatever a spec
// configured. It is a plain struct rather than a Counterfeiter mock, matching
// fakeRefClient in claims_test.go.
type fakeLockClient struct {
	takeResult    gitrest.LockResult
	takeErr       error
	readState     gitrest.LockState
	readErr       error
	releaseResult gitrest.LockReleaseResult
	releaseErr    error
	calls         int
	lastPath      string
	lastTake      gitrest.LockRequest
	lastLockID    string
}

func (f *fakeLockClient) TakeLock(
	_ context.Context,
	path string,
	request gitrest.LockRequest,
) (gitrest.LockResult, error) {
	f.calls++
	f.lastPath = path
	f.lastTake = request
	if f.takeErr != nil {
		return gitrest.LockResult{}, f.takeErr
	}
	return f.takeResult, nil
}

func (f *fakeLockClient) ReadLock(
	_ context.Context,
	path string,
) (gitrest.LockState, error) {
	f.calls++
	f.lastPath = path
	if f.readErr != nil {
		return gitrest.LockState{}, f.readErr
	}
	return f.readState, nil
}

func (f *fakeLockClient) ReleaseLock(
	_ context.Context,
	path string,
	lockID string,
) (gitrest.LockReleaseResult, error) {
	f.calls++
	f.lastPath = path
	f.lastLockID = lockID
	if f.releaseErr != nil {
		return gitrest.LockReleaseResult{}, f.releaseErr
	}
	return f.releaseResult, nil
}

// recordedLockCall is one request the contract test server received.
type recordedLockCall struct {
	method string
	path   string
	query  string
	body   string
}

// lockContractServer implements git-rest spec 028's three lock endpoints and
// records every request. handle, when set, decides the answer per call.
type lockContractServer struct {
	mu     sync.Mutex
	calls  []recordedLockCall
	handle func(call recordedLockCall) (int, string)
}

func (s *lockContractServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	call := recordedLockCall{
		method: r.Method,
		path:   r.URL.EscapedPath(),
		query:  r.URL.RawQuery,
		body:   string(body),
	}
	s.mu.Lock()
	s.calls = append(s.calls, call)
	handle := s.handle
	s.mu.Unlock()
	status, answer := http.StatusOK, "{}"
	if handle != nil {
		status, answer = handle(call)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(answer))
}

func (s *lockContractServer) recorded() []recordedLockCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedLockCall{}, s.calls...)
}

var _ = Describe("Lock handlers", func() {
	const secret = "test-secret"

	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		index     *vaultapi.Index
		clock     libtime.CurrentDateTime
		client    *fakeLockClient
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-lock")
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
		client = &fakeLockClient{}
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

	call := func(
		router http.Handler,
		method, target, body string,
	) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		request.Header.Set("X-Gateway-Secret", secret)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	decodeMap := func(recorder *httptest.ResponseRecorder) map[string]any {
		var body map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		return body
	}

	errorCode := func(recorder *httptest.ResponseRecorder) handler.LockErrorCode {
		var body struct {
			Error struct {
				Code    handler.LockErrorCode `json:"code"`
				Message string                `json:"message"`
			} `json:"error"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body.Error.Message).NotTo(BeEmpty())
		return body.Error.Code
	}

	expectNoLockData := func(recorder *httptest.ResponseRecorder) {
		var raw map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &raw)).To(Succeed())
		for _, key := range []string{
			"lock_id", "lock_valid_until", "lock_job", "status", "phase", "head_sha",
		} {
			Expect(raw).NotTo(HaveKey(key))
		}
	}

	validBody := `{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"lock-1",` +
		`"lock_valid_until":"2026-12-25T12:00:00Z",` +
		`"lock_keys":["task/task-1","pr/Seibert-Data/agent/60","repo/Seibert-Data/agent"]}`

	Describe("AC1 relay contract with a git-rest test server", func() {
		var (
			server *lockContractServer
			httpS  *httptest.Server
			router http.Handler
		)

		BeforeEach(func() {
			server = &lockContractServer{}
			httpS = httptest.NewServer(server)
			router = newRouter(handler.LockDeps{
				Enabled: true,
				Client: gitrest.NewLockClient(
					httpS.URL,
					secret,
					&http.Client{Timeout: 10 * time.Second},
					time.Minute,
				),
			})
		})

		AfterEach(func() {
			httpS.Close()
		})

		It("takes the lock, forwarding the five fields verbatim", func() {
			server.handle = func(_ recordedLockCall) (int, string) {
				return http.StatusOK, `{"lock_id":"lock-1",` +
					`"lock_valid_until":"2026-12-25T12:00:00Z",` +
					`"status":"in_progress","phase":"planning","head_sha":"abc123"}`
			}
			recorder := call(router, http.MethodPost, "/api/v1/tasks/task-1/lock", validBody)
			Expect(recorder.Code).To(Equal(http.StatusOK))
			body := decodeMap(recorder)
			Expect(body["task_id"]).To(Equal("task-1"))
			Expect(body["path"]).To(Equal("25 Tasks/Alpha.md"))
			Expect(body["lock_id"]).To(Equal("lock-1"))
			Expect(body["lock_valid_until"]).To(Equal("2026-12-25T12:00:00Z"))
			Expect(body["status"]).To(Equal("in_progress"))
			Expect(body["phase"]).To(Equal("planning"))
			Expect(body["head_sha"]).To(Equal("abc123"))

			calls := server.recorded()
			Expect(calls).To(HaveLen(1))
			Expect(calls[0].method).To(Equal(http.MethodPost))
			Expect(calls[0].path).To(Equal("/api/v1/locks/25%20Tasks/Alpha.md"))
			var sent gitrest.LockRequest
			Expect(json.Unmarshal([]byte(calls[0].body), &sent)).To(Succeed())
			Expect(sent).To(Equal(gitrest.LockRequest{
				LockCluster:    "nukeprod",
				LockJob:        "job-1",
				LockID:         "lock-1",
				LockValidUntil: "2026-12-25T12:00:00Z",
				LockKeys: []string{
					"task/task-1",
					"pr/Seibert-Data/agent/60",
					"repo/Seibert-Data/agent",
				},
			}))
		})

		It("checks the lock and relays status, phase and lock_job", func() {
			server.handle = func(_ recordedLockCall) (int, string) {
				return http.StatusOK, `{"lock_id":"lock-1",` +
					`"lock_valid_until":"2026-12-25T12:00:00Z","lock_job":"job-1",` +
					`"status":"in_progress","phase":"planning","head_sha":"abc123"}`
			}
			recorder := call(router, http.MethodGet, "/api/v1/tasks/task-1/lock", "")
			Expect(recorder.Code).To(Equal(http.StatusOK))
			body := decodeMap(recorder)
			Expect(body["task_id"]).To(Equal("task-1"))
			Expect(body["path"]).To(Equal("25 Tasks/Alpha.md"))
			Expect(body["lock_id"]).To(Equal("lock-1"))
			Expect(body["lock_valid_until"]).To(Equal("2026-12-25T12:00:00Z"))
			Expect(body["lock_job"]).To(Equal("job-1"))
			Expect(body["status"]).To(Equal("in_progress"))
			Expect(body["phase"]).To(Equal("planning"))
			Expect(body["head_sha"]).To(Equal("abc123"))
			Expect(body).NotTo(HaveKey("locked"))

			calls := server.recorded()
			Expect(calls).To(HaveLen(1))
			Expect(calls[0].method).To(Equal(http.MethodGet))
			Expect(calls[0].path).To(Equal("/api/v1/locks/25%20Tasks/Alpha.md"))
		})

		It("relays an empty and an unparseable expiry verbatim on check", func() {
			for _, until := range []string{"", "not-a-time"} {
				server.calls = nil
				answer := fmt.Sprintf(
					`{"lock_id":"lock-1","lock_valid_until":%q,"lock_job":"job-1",`+
						`"status":"in_progress","phase":"planning","head_sha":"abc123"}`,
					until,
				)
				server.handle = func(_ recordedLockCall) (int, string) {
					return http.StatusOK, answer
				}
				recorder := call(router, http.MethodGet, "/api/v1/tasks/task-1/lock", "")
				Expect(recorder.Code).To(Equal(http.StatusOK))
				body := decodeMap(recorder)
				Expect(body["lock_id"]).To(Equal("lock-1"))
				Expect(body["lock_valid_until"]).To(Equal(until))
			}
		})

		It("relays present empty status, phase and lock_job as empty strings", func() {
			server.handle = func(_ recordedLockCall) (int, string) {
				return http.StatusOK, `{"lock_id":"","lock_valid_until":"",` +
					`"lock_job":"","status":"","phase":"","head_sha":"abc123"}`
			}
			recorder := call(router, http.MethodGet, "/api/v1/tasks/task-1/lock", "")
			Expect(recorder.Code).To(Equal(http.StatusOK))
			body := decodeMap(recorder)
			Expect(body["lock_id"]).To(Equal(""))
			Expect(body["lock_valid_until"]).To(Equal(""))
			Expect(body["lock_job"]).To(Equal(""))
			Expect(body["status"]).To(Equal(""))
			Expect(body["phase"]).To(Equal(""))
			Expect(body).NotTo(HaveKey("locked"))
		})

		It("answers 503 when an older git-rest omits status or phase", func() {
			for _, answer := range []string{
				`{"lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z",` +
					`"phase":"planning","head_sha":"abc123"}`,
				`{"lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z",` +
					`"status":"in_progress","head_sha":"abc123"}`,
			} {
				server.handle = func(_ recordedLockCall) (int, string) {
					return http.StatusOK, answer
				}
				recorder := call(router, http.MethodPost, "/api/v1/tasks/task-1/lock", validBody)
				Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
				Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeLockUpstreamFailed))
				expectNoLockData(recorder)
			}
		})

		It("answers 503 when a check answer omits status, phase or lock_job", func() {
			for _, answer := range []string{
				`{"lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z",` +
					`"lock_job":"job-1","phase":"planning","head_sha":"abc123"}`,
				`{"lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z",` +
					`"lock_job":"job-1","status":"in_progress","head_sha":"abc123"}`,
				`{"lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z",` +
					`"status":"in_progress","phase":"planning","head_sha":"abc123"}`,
			} {
				server.handle = func(_ recordedLockCall) (int, string) {
					return http.StatusOK, answer
				}
				recorder := call(router, http.MethodGet, "/api/v1/tasks/task-1/lock", "")
				Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
				Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeLockUpstreamFailed))
				expectNoLockData(recorder)
			}
		})

		It("releases the lock with the lock_id query", func() {
			server.handle = func(_ recordedLockCall) (int, string) {
				return http.StatusOK, `{"head_sha":"abc123"}`
			}
			recorder := call(
				router, http.MethodDelete,
				"/api/v1/tasks/task-1/lock?lock_id=lock-1", "",
			)
			Expect(recorder.Code).To(Equal(http.StatusOK))
			body := decodeMap(recorder)
			Expect(body["task_id"]).To(Equal("task-1"))
			Expect(body["path"]).To(Equal("25 Tasks/Alpha.md"))
			Expect(body["head_sha"]).To(Equal("abc123"))
			Expect(body).NotTo(HaveKey("lock_id"))

			calls := server.recorded()
			Expect(calls).To(HaveLen(1))
			Expect(calls[0].method).To(Equal(http.MethodDelete))
			Expect(calls[0].path).To(Equal("/api/v1/locks/25%20Tasks/Alpha.md"))
			Expect(calls[0].query).To(Equal("lock_id=lock-1"))
		})

		It("relays 409 LOCK_HELD byte-for-byte", func() {
			const heldBody = `{"error":{"code":"LOCK_HELD","message":"held"},` +
				`"lock_id":"other-lock","lock_valid_until":"2026-12-25T12:00:00Z",` +
				`"lock_keys":["task/task-1"]}`
			server.handle = func(_ recordedLockCall) (int, string) {
				return http.StatusConflict, heldBody
			}
			recorder := call(router, http.MethodPost, "/api/v1/tasks/task-1/lock", validBody)
			Expect(recorder.Code).To(Equal(http.StatusConflict))
			Expect(recorder.Body.String()).To(Equal(heldBody))
		})

		It("relays the idempotent repeat take with the fetched head and no new commit", func() {
			commits := 0
			server.handle = func(call recordedLockCall) (int, string) {
				if call.method == http.MethodPost {
					var sent gitrest.LockRequest
					Expect(json.Unmarshal([]byte(call.body), &sent)).To(Succeed())
					if sent.LockID == "lock-1" && commits == 0 {
						commits++
					}
				}
				return http.StatusOK, `{"lock_id":"lock-1",` +
					`"lock_valid_until":"2026-12-25T12:00:00Z",` +
					`"status":"in_progress","phase":"planning","head_sha":"head-1"}`
			}
			first := call(router, http.MethodPost, "/api/v1/tasks/task-1/lock", validBody)
			Expect(first.Code).To(Equal(http.StatusOK))
			Expect(decodeMap(first)["head_sha"]).To(Equal("head-1"))

			repeat := call(router, http.MethodPost, "/api/v1/tasks/task-1/lock", validBody)
			Expect(repeat.Code).To(Equal(http.StatusOK))
			Expect(decodeMap(repeat)["head_sha"]).To(Equal("head-1"))
			Expect(commits).To(Equal(1))
		})

		It("relays an exhausted take as 409 LOCK_CONFLICT byte-for-byte", func() {
			const conflictBody = `{"error":{"code":"LOCK_CONFLICT","message":"conflict"}}`
			server.handle = func(_ recordedLockCall) (int, string) {
				return http.StatusConflict, conflictBody
			}
			recorder := call(router, http.MethodPost, "/api/v1/tasks/task-1/lock", validBody)
			Expect(recorder.Code).To(Equal(http.StatusConflict))
			Expect(recorder.Body.String()).To(Equal(conflictBody))
		})
	})

	Describe("AC2 failed read or lost reply fails closed", func() {
		BeforeEach(func() {
			client.takeResult = gitrest.LockResult{
				LockID: "lock-1", LockValidUntil: "2026-12-25T12:00:00Z",
				Status: "in_progress", Phase: "planning", HeadSHA: "abc123",
			}
			client.readState = gitrest.LockState{
				LockID: "lock-1", LockValidUntil: "2026-12-25T12:00:00Z",
				LockJob: "job-1", Status: "in_progress", Phase: "planning", HeadSHA: "abc123",
			}
			client.releaseResult = gitrest.LockReleaseResult{HeadSHA: "abc123"}
		})

		DescribeTable("each failure category becomes 503 on check, take and release",
			func(makeErr func() error) {
				router := newRouter(handler.LockDeps{Enabled: true, Client: client})

				client.readErr = makeErr()
				recorder := call(router, http.MethodGet, "/api/v1/tasks/task-1/lock", "")
				Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
				Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeLockUpstreamFailed))
				expectNoLockData(recorder)

				client.takeErr = makeErr()
				recorder = call(router, http.MethodPost, "/api/v1/tasks/task-1/lock", validBody)
				Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
				Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeLockUpstreamFailed))
				expectNoLockData(recorder)

				client.releaseErr = makeErr()
				recorder = call(
					router, http.MethodDelete,
					"/api/v1/tasks/task-1/lock?lock_id=lock-1", "",
				)
				Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
				Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeLockUpstreamFailed))
				expectNoLockData(recorder)
			},
			Entry("unreachable git-rest", func() error {
				return fmt.Errorf("%w: dial tcp: connection refused", gitrest.ErrLockUpstream)
			}),
			Entry("timeout", func() error {
				return fmt.Errorf("%w: %w", gitrest.ErrLockUpstream, context.DeadlineExceeded)
			}),
			Entry("unknown answer", func() error {
				return fmt.Errorf("%w: decode response", gitrest.ErrLockUpstream)
			}),
		)

		It("maps malformed 200s and 500 from a real git-rest server to 503", func() {
			server := &lockContractServer{}
			httpS := httptest.NewServer(server)
			defer httpS.Close()
			router := newRouter(handler.LockDeps{
				Enabled: true,
				Client: gitrest.NewLockClient(
					httpS.URL, secret,
					&http.Client{Timeout: 10 * time.Second}, time.Minute,
				),
			})
			answers := []struct {
				status int
				body   string
			}{
				{http.StatusOK, `not json`},
				{
					http.StatusOK,
					`{"lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z","status":"in_progress","phase":"planning"}`,
				},
				{
					http.StatusOK,
					`{"lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z","head_sha":"abc123"}`,
				},
				{
					http.StatusOK,
					`{"lock_id":"","lock_valid_until":"2026-12-25T12:00:00Z","lock_job":"","status":"","phase":"","head_sha":"abc123"}`,
				},
				{http.StatusInternalServerError, `internal error`},
			}
			for _, answer := range answers {
				server.handle = func(_ recordedLockCall) (int, string) {
					return answer.status, answer.body
				}
				recorder := call(router, http.MethodGet, "/api/v1/tasks/task-1/lock", "")
				Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
				Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeLockUpstreamFailed))
				expectNoLockData(recorder)
			}
		})
	})

	Describe("AC5 validation and status relay", func() {
		var router http.Handler

		BeforeEach(func() {
			router = newRouter(handler.LockDeps{Enabled: true, Client: client})
		})

		DescribeTable("a bad take body is refused before any git-rest call",
			func(body string) {
				recorder := call(router, http.MethodPost, "/api/v1/tasks/task-1/lock", body)
				Expect(recorder.Code).To(Equal(http.StatusBadRequest))
				Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeInvalidBody))
				Expect(client.calls).To(BeZero())
			},
			Entry(
				"missing lock_cluster",
				`{"lock_job":"job-1","lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1"]}`,
			),
			Entry(
				"empty lock_cluster",
				`{"lock_cluster":"","lock_job":"job-1","lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1"]}`,
			),
			Entry(
				"missing lock_job",
				`{"lock_cluster":"nukeprod","lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1"]}`,
			),
			Entry(
				"empty lock_job",
				`{"lock_cluster":"nukeprod","lock_job":"","lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1"]}`,
			),
			Entry(
				"missing lock_id",
				`{"lock_cluster":"nukeprod","lock_job":"job-1","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1"]}`,
			),
			Entry(
				"empty lock_id",
				`{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1"]}`,
			),
			Entry(
				"missing lock_valid_until",
				`{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"lock-1","lock_keys":["task/task-1"]}`,
			),
			Entry(
				"empty lock_valid_until",
				`{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"lock-1","lock_valid_until":"","lock_keys":["task/task-1"]}`,
			),
			Entry(
				"non-RFC3339 lock_valid_until",
				`{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"lock-1","lock_valid_until":"tomorrow","lock_keys":["task/task-1"]}`,
			),
			Entry(
				"missing lock_keys",
				`{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z"}`,
			),
			Entry(
				"empty lock_keys",
				`{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":[]}`,
			),
			Entry(
				"empty string in lock_keys",
				`{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1",""]}`,
			),
			Entry(
				"unknown JSON field",
				`{"lock_cluster":"nukeprod","lock_job":"job-1","lock_id":"lock-1","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1"],"extra":true}`,
			),
		)

		It("refuses a release without lock_id", func() {
			recorder := call(router, http.MethodDelete, "/api/v1/tasks/task-1/lock", "")
			Expect(recorder.Code).To(Equal(http.StatusBadRequest))
			Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeInvalidBody))
			Expect(client.calls).To(BeZero())
		})

		It("answers 404 for an unknown task id on every method", func() {
			for _, tc := range []struct{ method, body string }{
				{http.MethodPost, validBody},
				{http.MethodGet, ""},
				{http.MethodDelete, ""},
			} {
				recorder := call(router, tc.method, "/api/v1/tasks/unknown/lock", tc.body)
				Expect(recorder.Code).To(Equal(http.StatusNotFound))
				Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeNotFound))
			}
			Expect(client.calls).To(BeZero())
		})

		It("answers 404 for a task row outside the tasks directory's top level", func() {
			index.UpsertTask(ctx, domain.NewPage(
				map[string]any{"task_identifier": "sub-1", "status": "in_progress"},
				domain.FileMetadata{
					Name:     "Sub",
					FilePath: filepath.Join(vaultPath, "25 Tasks", "Archive", "Sub.md"),
				},
				domain.Content("---\ntask_identifier: sub-1\nstatus: in_progress\n---\nbody\n"),
			))
			recorder := call(
				router, http.MethodPost, "/api/v1/tasks/sub-1/lock", validBody,
			)
			Expect(recorder.Code).To(Equal(http.StatusNotFound))
			Expect(errorCode(recorder)).To(Equal(handler.ErrorCodeNotFound))
			Expect(client.calls).To(BeZero())
		})

		DescribeTable("relays git-rest refusal bodies byte-for-byte",
			func(method, target, body string, status int, answer string) {
				lockErr := &gitrest.LockError{
					StatusCode: status,
					Body:       []byte(answer),
				}
				client.takeErr = lockErr
				client.readErr = lockErr
				client.releaseErr = lockErr
				recorder := call(router, method, target, body)
				Expect(recorder.Code).To(Equal(status))
				Expect(recorder.Body.String()).To(Equal(answer))
				Expect(client.calls).To(Equal(1))
			},
			Entry(
				"409 LOCK_HELD on take",
				http.MethodPost,
				"/api/v1/tasks/task-1/lock",
				validBody,
				http.StatusConflict,
				`{"error":{"code":"LOCK_HELD","message":"held"},"lock_id":"other","lock_valid_until":"2026-12-25T12:00:00Z","lock_keys":["task/task-1"]}`,
			),
			Entry("409 LOCK_CONFLICT on take", http.MethodPost, "/api/v1/tasks/task-1/lock",
				validBody, http.StatusConflict,
				`{"error":{"code":"LOCK_CONFLICT","message":"conflict"}}`),
			Entry("409 LOCK_ID_MISMATCH on release", http.MethodDelete,
				"/api/v1/tasks/task-1/lock?lock_id=lock-1", "", http.StatusConflict,
				`{"error":{"code":"LOCK_ID_MISMATCH","message":"mismatch"}}`),
			Entry("409 LOCK_ID_MISMATCH when the file has no lock fields",
				http.MethodDelete, "/api/v1/tasks/task-1/lock?lock_id=lock-1", "",
				http.StatusConflict,
				`{"error":{"code":"LOCK_ID_MISMATCH","message":"no lock on file"}}`),
			Entry("422 MISSING_FRONTMATTER on take", http.MethodPost,
				"/api/v1/tasks/task-1/lock", validBody,
				http.StatusUnprocessableEntity,
				`{"error":{"code":"MISSING_FRONTMATTER","message":"missing"}}`),
		)

		It("normalises git-rest 404, 400, 500 and 503", func() {
			for _, tc := range []struct {
				upstream int
				status   int
				code     handler.LockErrorCode
			}{
				{http.StatusNotFound, http.StatusNotFound, handler.ErrorCodeNotFound},
				{http.StatusBadRequest, http.StatusBadRequest, handler.ErrorCodeInvalidBody},
				{http.StatusInternalServerError, http.StatusServiceUnavailable, handler.ErrorCodeLockUpstreamFailed},
				{http.StatusServiceUnavailable, http.StatusServiceUnavailable, handler.ErrorCodeLockUpstreamFailed},
			} {
				client.readErr = &gitrest.LockError{
					StatusCode: tc.upstream,
					Body:       []byte(`{"error":"upstream"}`),
				}
				recorder := call(router, http.MethodGet, "/api/v1/tasks/task-1/lock", "")
				Expect(recorder.Code).To(Equal(tc.status))
				Expect(errorCode(recorder)).To(Equal(tc.code))
				if tc.code == handler.ErrorCodeLockUpstreamFailed {
					expectNoLockData(recorder)
				}
			}
		})
	})

	Describe("AC4 default config registers no lock route", func() {
		It("answers 404 on all three methods with no git-rest call", func() {
			router := handler.NewHandler(
				ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "test",
				&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
			)
			for _, tc := range []struct{ method, body string }{
				{http.MethodPost, validBody},
				{http.MethodGet, ""},
				{http.MethodDelete, ""},
			} {
				recorder := call(router, tc.method, "/api/v1/tasks/task-1/lock", tc.body)
				Expect(recorder.Code).To(Equal(http.StatusNotFound))
			}
			Expect(client.calls).To(BeZero())
		})

		It("also answers 404 when the deps are disabled or the client is nil", func() {
			for _, lock := range []handler.LockDeps{
				{Enabled: false, Client: client},
				{Enabled: true, Client: nil},
			} {
				router := newRouter(lock)
				recorder := call(
					router, http.MethodGet, "/api/v1/tasks/task-1/lock", "",
				)
				Expect(recorder.Code).To(Equal(http.StatusNotFound))
			}
			Expect(client.calls).To(BeZero())
		})
	})

	Describe("AC6 gateway gate", func() {
		It("refuses a lock call without the gateway secret before the handler runs", func() {
			client.readState = gitrest.LockState{HeadSHA: "abc123"}
			router := newRouter(handler.LockDeps{Enabled: true, Client: client})

			request := httptest.NewRequest(
				http.MethodGet, "/api/v1/tasks/task-1/lock", nil,
			)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			Expect(recorder.Code).To(Equal(http.StatusUnauthorized))
			Expect(client.calls).To(BeZero())

			authorized := call(router, http.MethodGet, "/api/v1/tasks/task-1/lock", "")
			Expect(authorized.Code).To(Equal(http.StatusOK))
			Expect(client.calls).To(Equal(1))
		})
	})

	// Guard against a regression that wraps a relayed status into a structured
	// error instead of keeping the bytes: the helper above compares raw bodies.
	It("keeps the raw body on a relayed conflict without re-encoding", func() {
		router := newRouter(handler.LockDeps{Enabled: true, Client: client})
		answer := `{ "error" : {"code":"LOCK_HELD","message":"held"} }`
		client.takeErr = &gitrest.LockError{
			StatusCode: http.StatusConflict,
			Body:       []byte(answer),
		}
		recorder := call(router, http.MethodPost, "/api/v1/tasks/task-1/lock", validBody)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(recorder.Body.String()).To(Equal(answer))
		Expect(stderrors.Is(client.takeErr, gitrest.ErrLockUpstream)).To(BeFalse())
	})
})

// lockOffFixtureTask is the deterministic pre-change fixture page carrying the
// five lock fields, pinned so updated_at is stable in the golden comparison.
const lockOffFixtureTask = "---\n" +
	"task_identifier: task-1\n" +
	"status: in_progress\n" +
	"phase: execution\n" +
	"lock_cluster: nukeprod\n" +
	"lock_job: job-1\n" +
	"lock_id: lock-1\n" +
	"lock_valid_until: 2026-12-25T12:00:00Z\n" +
	"lock_keys:\n" +
	"    - task/task-1\n" +
	"    - pr/Seibert-Data/agent/60\n" +
	"    - repo/Seibert-Data/agent\n" +
	"---\n\nBody\n"

// newLockOffGoldenFixture builds the deterministic one-task vault the golden
// file was generated from, with pinned mtimes and a fixed injected clock.
func newLockOffGoldenFixture(
	ctx context.Context,
) (*vaultapi.Index, string, libtime.CurrentDateTime) {
	root := GinkgoT().TempDir()
	tasksDir := filepath.Join(root, "25 Tasks")
	Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
	Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
	alphaPath := filepath.Join(tasksDir, "Alpha.md")
	Expect(os.WriteFile(alphaPath, []byte(lockOffFixtureTask), 0o600)).To(Succeed())
	pinned := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	Expect(os.Chtimes(alphaPath, pinned, pinned)).To(Succeed())
	index := vaultapi.NewIndex(vaultapi.Config{
		VaultPath:   root,
		VaultName:   "test",
		TasksDir:    "25 Tasks",
		GoalsDir:    "24 Goals",
		LockEnabled: false,
	}, fakeMetrics{})
	Expect(index.Build(ctx, newTestStore())).To(Succeed())
	clock := libtime.NewCurrentDateTime()
	clock.SetNow(libtime.NewDateTime(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	return index, root, clock
}

func initLockTestGitRepo(vaultPath string) {
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", vaultPath}, args...)...)
		out, err := cmd.CombinedOutput()
		Expect(err).To(BeNil(), "git %v: %s", args, string(out))
	}
	run("init", "-q")
	run("config", "user.email", "test@local")
	run("config", "user.name", "test")
	run("add", "-A")
	run("commit", "-qm", "seed")
}

var _ = Describe("Lock list", func() {
	const secret = "test-secret"

	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		clock     libtime.CurrentDateTime
		client    *fakeLockClient
	)

	BeforeEach(func() {
		ctx = context.Background()
		client = &fakeLockClient{}
	})

	callRouter := func(
		router http.Handler,
		method, target string,
	) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, target, nil)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	Describe("AC3 live-lock list", func() {
		const offset = 90 * time.Second

		var index *vaultapi.Index

		BeforeEach(func() {
			vaultPath = GinkgoT().TempDir()
			tasksDir = filepath.Join(vaultPath, "25 Tasks")
			Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())

			base := time.Now().UTC().Truncate(time.Second).Add(offset)
			writeTask := func(name, frontmatter string) {
				Expect(os.WriteFile(
					filepath.Join(tasksDir, name+".md"),
					[]byte("---\n"+frontmatter+"---\n\nBody\n"),
					0o600,
				)).To(Succeed())
			}
			writeTask("LiveLock", "task_identifier: live-lock\n"+
				"status: in_progress\nphase: execution\n"+
				"lock_cluster: nukeprod\nlock_job: job-live\n"+
				"lock_id: lock-live\n"+
				"lock_valid_until: "+base.Add(5*time.Minute).Format(time.RFC3339)+"\n"+
				"lock_keys:\n"+
				"    - task/live-lock\n"+
				"    - pr/Seibert-Data/agent/60\n"+
				"    - repo/Seibert-Data/agent\n")
			writeTask("EndedLock", "task_identifier: ended-lock\n"+
				"status: in_progress\nphase: execution\n"+
				"lock_cluster: nukeprod\nlock_job: job-ended\n"+
				"lock_id: lock-ended\n"+
				"lock_valid_until: "+base.Add(-5*time.Minute).Format(time.RFC3339)+"\n")
			writeTask("MarginLock", "task_identifier: margin-lock\n"+
				"status: in_progress\nphase: execution\n"+
				"lock_cluster: nukeprod\nlock_job: job-margin\n"+
				"lock_id: lock-margin\n"+
				"lock_valid_until: "+base.Add(-1*time.Minute).Format(time.RFC3339)+"\n")
			writeTask("BadExpiryLock", "task_identifier: bad-expiry-lock\n"+
				"status: in_progress\nphase: execution\n"+
				"lock_cluster: nukeprod\nlock_job: job-bad\n"+
				"lock_id: lock-bad\nlock_valid_until: not-a-time\n")
			writeTask("NoExpiryLock", "task_identifier: no-expiry-lock\n"+
				"status: in_progress\nphase: execution\n"+
				"lock_cluster: nukeprod\nlock_job: job-no-expiry\n"+
				"lock_id: lock-no-expiry\n")
			writeTask("Unlocked", "task_identifier: unlocked\n"+
				"status: in_progress\nphase: execution\n")

			initLockTestGitRepo(vaultPath)

			index = vaultapi.NewIndex(vaultapi.Config{
				VaultPath:   vaultPath,
				VaultName:   "test",
				TasksDir:    "25 Tasks",
				GoalsDir:    "24 Goals",
				LockEnabled: true,
			}, fakeMetrics{})
			Expect(index.Build(ctx, newTestStore())).To(Succeed())
			clock = libtime.NewCurrentDateTime()
			clock.SetNow(libtime.DateTime(index.LastConfirmed().Add(offset)))
		})

		It("returns only live locks with keys and a truthful envelope", func() {
			router := handler.NewHandlerWithLocks(
				ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "test",
				&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
				handler.LockDeps{Enabled: true, Client: client},
			)
			recorder := callRouter(router, http.MethodGet, "/api/v1/locks")
			Expect(recorder.Code).To(Equal(http.StatusOK))

			var body handler.LockListResponse
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.Total).To(Equal(4))
			Expect(body.Items).To(HaveLen(4))
			Expect(body.Vault).To(Equal("test"))
			Expect(body.Head).To(Equal(index.Head()))
			Expect(body.Head).NotTo(BeEmpty())
			now := clock.Now().Time()
			expectedAge := int64(
				now.Truncate(time.Second).
					Sub(index.LastConfirmed().Truncate(time.Second)).
					Seconds(),
			)
			Expect(body.IndexAgeSeconds).To(Equal(expectedAge))
			Expect(body.IndexAgeSeconds).To(Equal(int64(offset.Seconds())))
			Expect(body.AsOf).To(Equal(index.LastConfirmed().UTC().Format(time.RFC3339)))

			paths := make([]string, 0, len(body.Items))
			for _, item := range body.Items {
				paths = append(paths, item.Path)
			}
			Expect(paths).To(Equal([]string{
				"25 Tasks/BadExpiryLock.md",
				"25 Tasks/LiveLock.md",
				"25 Tasks/MarginLock.md",
				"25 Tasks/NoExpiryLock.md",
			}))

			live := body.Items[1]
			Expect(live.TaskID).To(Equal("live-lock"))
			Expect(live.Title).To(Equal("LiveLock"))
			Expect(live.Path).To(Equal("25 Tasks/LiveLock.md"))
			Expect(live.LockCluster).To(Equal("nukeprod"))
			Expect(live.LockJob).To(Equal("job-live"))
			Expect(live.LockID).To(Equal("lock-live"))
			Expect(live.LockValidUntil).NotTo(BeEmpty())
			Expect(live.LockKeys).To(Equal([]string{
				"task/live-lock",
				"pr/Seibert-Data/agent/60",
				"repo/Seibert-Data/agent",
			}))

			var raw struct {
				Items []map[string]any `json:"items"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &raw)).To(Succeed())
			for _, item := range raw.Items {
				for _, key := range []string{
					"task_id", "title", "path", "lock_cluster", "lock_job",
					"lock_id", "lock_valid_until", "lock_keys",
				} {
					Expect(item).To(HaveKey(key))
				}
			}
			Expect(client.calls).To(BeZero())
		})
	})

	Describe("AC4 golden and default config", func() {
		It("keeps the task list output identical to the golden when disabled", func() {
			index, root, clock := newLockOffGoldenFixture(ctx)
			router := handler.NewHandler(
				ctx, index, newTestStore(), secret, root, "25 Tasks", "test",
				&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
			)
			recorder := callRouter(router, http.MethodGet, "/api/v1/tasks")
			Expect(recorder.Code).To(Equal(http.StatusOK))

			goldenBytes, err := os.ReadFile(
				filepath.Join("testdata", "lock-off-task-list.json"),
			)
			Expect(err).To(BeNil())

			var actual, golden map[string]any
			Expect(json.Unmarshal(recorder.Body.Bytes(), &actual)).To(Succeed())
			Expect(json.Unmarshal(goldenBytes, &golden)).To(Succeed())
			actual["index_age_seconds"] = float64(0)
			golden["index_age_seconds"] = float64(0)
			Expect(actual).To(Equal(golden))

			items, ok := actual["items"].([]any)
			Expect(ok).To(BeTrue())
			Expect(items).To(HaveLen(1))
			row, ok := items[0].(map[string]any)
			Expect(ok).To(BeTrue())
			for key := range row {
				Expect(key).NotTo(HavePrefix("lock_"))
			}
		})

		It("answers 404 on every lock route with default config and no client call", func() {
			index, root, clock := newLockOffGoldenFixture(ctx)
			router := handler.NewHandler(
				ctx, index, newTestStore(), secret, root, "25 Tasks", "test",
				&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
			)
			for _, tc := range []struct{ method, target string }{
				{http.MethodPost, "/api/v1/tasks/task-1/lock"},
				{http.MethodGet, "/api/v1/tasks/task-1/lock"},
				{http.MethodDelete, "/api/v1/tasks/task-1/lock"},
				{http.MethodGet, "/api/v1/locks"},
			} {
				recorder := callRouter(router, tc.method, tc.target)
				Expect(recorder.Code).To(Equal(http.StatusNotFound))
			}
			Expect(client.calls).To(BeZero())

			disabledRouter := handler.NewHandlerWithLocks(
				ctx, index, newTestStore(), secret, root, "25 Tasks", "test",
				&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
				handler.LockDeps{Enabled: false, Client: client},
			)
			for _, tc := range []struct{ method, target string }{
				{http.MethodPost, "/api/v1/tasks/task-1/lock"},
				{http.MethodGet, "/api/v1/tasks/task-1/lock"},
				{http.MethodDelete, "/api/v1/tasks/task-1/lock"},
				{http.MethodGet, "/api/v1/locks"},
			} {
				recorder := callRouter(disabledRouter, tc.method, tc.target)
				Expect(recorder.Code).To(Equal(http.StatusNotFound))
			}
			Expect(client.calls).To(BeZero())
		})
	})
})
