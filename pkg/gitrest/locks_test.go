// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gitrest_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/gitrest"
)

var _ = Describe("LockClient", func() {
	var (
		ctx               context.Context
		server            *httptest.Server
		client            gitrest.LockClient
		methodSeen        string
		pathSeen          string
		querySeen         string
		secretSeen        string
		secretPresent     bool
		initiatorSeen     string
		contentTypeSeen   string
		bodySeen          string
		status            int
		answer            string
		delay             time.Duration
		lockTimeout       time.Duration
		baseHTTPTimeout   time.Duration
		gatewaySecretSeen string
	)

	BeforeEach(func() {
		ctx = context.Background()
		status = http.StatusOK
		answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","lock_job":"job-1","status":"in_progress","phase":"planning","head_sha":"abc123"}`
		delay = 0
		lockTimeout = 5 * time.Second
		baseHTTPTimeout = 0
		gatewaySecretSeen = "shared-secret"
		methodSeen = ""
		pathSeen = ""
		querySeen = ""
		secretSeen = ""
		secretPresent = false
		initiatorSeen = ""
		contentTypeSeen = ""
		bodySeen = ""
		server = httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				methodSeen = r.Method
				pathSeen = r.URL.EscapedPath()
				querySeen = r.URL.RawQuery
				secretSeen = r.Header.Get(gitrest.HeaderGatewaySecret)
				_, secretPresent = r.Header[http.CanonicalHeaderKey(gitrest.HeaderGatewaySecret)]
				initiatorSeen = r.Header.Get(gitrest.HeaderGatewayInitator)
				contentTypeSeen = r.Header.Get("Content-Type")
				body, _ := io.ReadAll(r.Body)
				bodySeen = string(body)
				if delay > 0 {
					time.Sleep(delay)
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(answer))
			},
		))
	})

	AfterEach(func() {
		server.Close()
	})

	newClient := func() gitrest.LockClient {
		base := &http.Client{Timeout: baseHTTPTimeout}
		return gitrest.NewLockClient(
			server.URL,
			gatewaySecretSeen,
			base,
			lockTimeout,
		)
	}

	Describe("headers and wire shape", func() {
		It("takes the lock with gateway headers, escaped path and JSON body", func() {
			client = newClient()
			result, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockCluster:    "nukedev",
				LockJob:        "job-1",
				LockID:         "lock-1",
				LockValidUntil: "2026-12-23T12:00:00Z",
				LockKeys:       []string{"task/abc", "pr/1", "repo/main"},
			})
			Expect(err).To(BeNil())
			Expect(methodSeen).To(Equal(http.MethodPost))
			Expect(pathSeen).To(Equal("/api/v1/locks/25%20Tasks/Name.md"))
			Expect(initiatorSeen).To(Equal(gitrest.Initiator))
			Expect(secretSeen).To(Equal("shared-secret"))
			Expect(secretPresent).To(BeTrue())
			Expect(contentTypeSeen).To(Equal("application/json"))

			var sent gitrest.LockRequest
			Expect(json.Unmarshal([]byte(bodySeen), &sent)).To(Succeed())
			Expect(sent).To(Equal(gitrest.LockRequest{
				LockCluster:    "nukedev",
				LockJob:        "job-1",
				LockID:         "lock-1",
				LockValidUntil: "2026-12-23T12:00:00Z",
				LockKeys:       []string{"task/abc", "pr/1", "repo/main"},
			}))
			Expect(result).To(Equal(gitrest.LockResult{
				LockID:         "lock-1",
				LockValidUntil: "2026-12-23T12:00:00Z",
				Status:         "in_progress",
				Phase:          "planning",
				HeadSHA:        "abc123",
			}))
		})

		It("sends no secret header when no gateway secret is configured", func() {
			gatewaySecretSeen = ""
			client = newClient()
			_, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).To(BeNil())
			Expect(secretPresent).To(BeFalse())
			Expect(initiatorSeen).To(Equal(gitrest.Initiator))
		})

		It("reads the lock on the escaped path and decodes the state", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","lock_job":"job-1","status":"in_progress","phase":"planning","head_sha":"abc123"}`
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).To(BeNil())
			Expect(methodSeen).To(Equal(http.MethodGet))
			Expect(pathSeen).To(Equal("/api/v1/locks/25%20Tasks/Name.md"))
			Expect(initiatorSeen).To(Equal(gitrest.Initiator))
			Expect(secretSeen).To(Equal("shared-secret"))
			Expect(state).To(Equal(gitrest.LockState{
				LockID:         "lock-1",
				LockValidUntil: "2026-12-23T12:00:00Z",
				LockJob:        "job-1",
				Status:         "in_progress",
				Phase:          "planning",
				HeadSHA:        "abc123",
			}))
		})

		It("releases the lock with the escaped lock_id query and decodes head_sha", func() {
			client = newClient()
			answer = `{"head_sha":"abc123"}`
			result, err := client.ReleaseLock(ctx, "25 Tasks/Name.md", "lock id/1")
			Expect(err).To(BeNil())
			Expect(methodSeen).To(Equal(http.MethodDelete))
			Expect(pathSeen).To(Equal("/api/v1/locks/25%20Tasks/Name.md"))
			Expect(querySeen).To(Equal("lock_id=lock+id%2F1"))
			Expect(initiatorSeen).To(Equal(gitrest.Initiator))
			Expect(secretSeen).To(Equal("shared-secret"))
			Expect(result).To(Equal(gitrest.LockReleaseResult{HeadSHA: "abc123"}))
		})
	})

	Describe("read answers relayed verbatim", func() {
		It("accepts a lock id with an empty expiry", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"","lock_job":"job-1","status":"in_progress","phase":"planning","head_sha":"abc123"}`
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).To(BeNil())
			Expect(state).To(Equal(gitrest.LockState{
				LockID:         "lock-1",
				LockValidUntil: "",
				LockJob:        "job-1",
				Status:         "in_progress",
				Phase:          "planning",
				HeadSHA:        "abc123",
			}))
		})

		It("accepts a lock id with an unparseable expiry verbatim", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"not-a-time","lock_job":"job-1","status":"in_progress","phase":"planning","head_sha":"abc123"}`
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).To(BeNil())
			Expect(state).To(Equal(gitrest.LockState{
				LockID:         "lock-1",
				LockValidUntil: "not-a-time",
				LockJob:        "job-1",
				Status:         "in_progress",
				Phase:          "planning",
				HeadSHA:        "abc123",
			}))
		})

		It("accepts an empty lock id and empty expiry as a free file", func() {
			client = newClient()
			answer = `{"lock_id":"","lock_valid_until":"","lock_job":"","status":"","phase":"","head_sha":"abc123"}`
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).To(BeNil())
			Expect(state).To(Equal(gitrest.LockState{
				LockID:         "",
				LockValidUntil: "",
				LockJob:        "",
				Status:         "",
				Phase:          "",
				HeadSHA:        "abc123",
			}))
		})
	})

	Describe("non-2xx answers are relayed LockErrors", func() {
		const heldBody = `{"error":{"code":"LOCK_HELD","message":"held"},"lock_id":"lock-2","lock_valid_until":"2026-12-23T12:00:00Z","lock_keys":["task/abc"]}`

		DescribeTable("keeps the exact status and raw body",
			func(code int, body string) {
				client = newClient()
				status = code
				answer = body
				_, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
					LockID: "lock-1",
				})
				Expect(err).NotTo(BeNil())
				var lockErr *gitrest.LockError
				Expect(errors.As(err, &lockErr)).To(BeTrue())
				Expect(lockErr.StatusCode).To(Equal(code))
				Expect(lockErr.Body).To(Equal([]byte(body)))
				Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeFalse())
			},
			Entry("409 LOCK_HELD", http.StatusConflict, heldBody),
			Entry("409 LOCK_CONFLICT", http.StatusConflict,
				`{"error":{"code":"LOCK_CONFLICT","message":"conflict"}}`),
			Entry("409 LOCK_ID_MISMATCH", http.StatusConflict,
				`{"error":{"code":"LOCK_ID_MISMATCH","message":"mismatch"}}`),
			Entry("422 MISSING_FRONTMATTER", http.StatusUnprocessableEntity,
				`{"error":{"code":"MISSING_FRONTMATTER","message":"missing"}}`),
			Entry("404", http.StatusNotFound, `{"error":{"code":"NOT_FOUND"}}`),
			Entry("400", http.StatusBadRequest, `{"error":{"code":"INVALID_BODY"}}`),
			Entry("500", http.StatusInternalServerError, `internal error`),
			Entry("503", http.StatusServiceUnavailable, `{"error":"unavailable"}`),
		)

		It("relays non-2xx from read and release too", func() {
			client = newClient()
			status = http.StatusConflict
			answer = heldBody
			_, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			var lockErr *gitrest.LockError
			Expect(errors.As(err, &lockErr)).To(BeTrue())
			Expect(lockErr.StatusCode).To(Equal(http.StatusConflict))
			Expect(lockErr.Body).To(Equal([]byte(heldBody)))

			_, err = client.ReleaseLock(ctx, "25 Tasks/Name.md", "lock-1")
			lockErr = nil
			Expect(errors.As(err, &lockErr)).To(BeTrue())
			Expect(lockErr.StatusCode).To(Equal(http.StatusConflict))
			Expect(lockErr.Body).To(Equal([]byte(heldBody)))
		})
	})

	Describe("upstream failures", func() {
		It("returns an upstream failure against a closed server", func() {
			closed := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {},
			))
			url := closed.URL
			closed.Close()
			client = gitrest.NewLockClient(url, "shared-secret", nil, time.Second)
			result, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(result).To(Equal(gitrest.LockResult{}))
		})

		It("returns an upstream failure on a short client timeout", func() {
			delay = 300 * time.Millisecond
			baseHTTPTimeout = 50 * time.Millisecond
			lockTimeout = 50 * time.Millisecond
			client = newClient()
			result, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(result).To(Equal(gitrest.LockResult{}))
		})

		It("returns an upstream failure when the caller context expires", func() {
			delay = 300 * time.Millisecond
			client = newClient()
			shortCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			state, err := client.ReadLock(shortCtx, "25 Tasks/Name.md")
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(state).To(Equal(gitrest.LockState{}))
		})

		It("returns an upstream failure for a non-JSON 200 body", func() {
			client = newClient()
			answer = `not json`
			result, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(result).To(Equal(gitrest.LockResult{}))
		})

		It("returns an upstream failure for a null 200 body", func() {
			client = newClient()
			answer = `null`
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(state).To(Equal(gitrest.LockState{}))
		})

		It("returns an upstream failure when take has no head_sha", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z"}`
			result, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(result).To(Equal(gitrest.LockResult{}))
		})

		It("returns an upstream failure when take has no lock_id", func() {
			client = newClient()
			answer = `{"lock_valid_until":"2026-12-23T12:00:00Z","head_sha":"abc123"}`
			result, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(result).To(Equal(gitrest.LockResult{}))
		})

		It("returns an upstream failure when read has no head_sha", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z"}`
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(state).To(Equal(gitrest.LockState{}))
		})

		It("returns an upstream failure when read has an expiry without a lock_id", func() {
			client = newClient()
			answer = `{"lock_id":"","lock_valid_until":"2026-12-23T12:00:00Z","head_sha":"abc123"}`
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(state).To(Equal(gitrest.LockState{}))
		})

		It("returns an upstream failure when release has no head_sha", func() {
			client = newClient()
			answer = `{}`
			result, err := client.ReleaseLock(ctx, "25 Tasks/Name.md", "lock-1")
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(result).To(Equal(gitrest.LockReleaseResult{}))
		})
	})

	Describe("status, phase and lock_job presence", func() {
		It("decodes take status and phase", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","status":"in_progress","phase":"planning","head_sha":"abc123"}`
			result, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(err).To(BeNil())
			Expect(result.Status).To(Equal("in_progress"))
			Expect(result.Phase).To(Equal("planning"))
		})

		It("decodes read status, phase and lock_job", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","lock_job":"job-1","status":"in_progress","phase":"planning","head_sha":"abc123"}`
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).To(BeNil())
			Expect(state.LockJob).To(Equal("job-1"))
			Expect(state.Status).To(Equal("in_progress"))
			Expect(state.Phase).To(Equal("planning"))
		})

		It("rejects a take answer missing status", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","phase":"planning","head_sha":"abc123"}`
			_, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("TakeLock: missing status"))
		})

		It("rejects a take answer missing phase", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","status":"in_progress","head_sha":"abc123"}`
			_, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("TakeLock: missing phase"))
		})

		It("rejects a read answer missing status", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","lock_job":"job-1","phase":"planning","head_sha":"abc123"}`
			_, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("ReadLock: missing status"))
		})

		It("rejects a read answer missing phase", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","lock_job":"job-1","status":"in_progress","head_sha":"abc123"}`
			_, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("ReadLock: missing phase"))
		})

		It("rejects a read answer missing lock_job", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","status":"in_progress","phase":"planning","head_sha":"abc123"}`
			_, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("ReadLock: missing lock_job"))
		})

		It("relays empty status, phase and lock_job present as empty strings", func() {
			client = newClient()
			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","lock_job":"","status":"","phase":"","head_sha":"abc123"}`
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).To(BeNil())
			Expect(state.LockJob).To(Equal(""))
			Expect(state.Status).To(Equal(""))
			Expect(state.Phase).To(Equal(""))

			answer = `{"lock_id":"lock-1","lock_valid_until":"2026-12-23T12:00:00Z","status":"","phase":"","head_sha":"abc123"}`
			result, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(err).To(BeNil())
			Expect(result.Status).To(Equal(""))
			Expect(result.Phase).To(Equal(""))
		})
	})

	Describe("timeouts", func() {
		It("lets a take outlive a short base client timeout when lockTimeout is longer", func() {
			delay = 15 * time.Second
			baseHTTPTimeout = 5 * time.Second
			lockTimeout = 60 * time.Second
			client = newClient()
			result, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
				LockID: "lock-1",
			})
			Expect(err).To(BeNil())
			Expect(result.LockID).To(Equal("lock-1"))
		})

		It("times out a read against a server that never answers after the base timeout", func() {
			silent := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					<-r.Context().Done()
				},
			))
			defer silent.Close()
			client = gitrest.NewLockClient(
				silent.URL,
				"shared-secret",
				&http.Client{Timeout: 10 * time.Second},
				60*time.Second,
			)
			state, err := client.ReadLock(ctx, "25 Tasks/Name.md")
			Expect(err).NotTo(BeNil())
			Expect(errors.Is(err, gitrest.ErrLockUpstream)).To(BeTrue())
			Expect(state).To(Equal(gitrest.LockState{}))
		})
	})

	Describe("write-stall tracker", func() {
		It("records nothing when built without WithHealth", func() {
			delay = 30 * time.Millisecond
			health := gitrest.NewHealthWithBounds(10*time.Millisecond, time.Minute)
			client = newClient()
			for i := 0; i < 3; i++ {
				_, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
					LockID: "lock-1",
				})
				Expect(err).To(BeNil())
			}
			stalled, _ := health.Stalled()
			Expect(stalled).To(BeFalse())
		})

		It("flips the tracker when WithHealth is attached", func() {
			delay = 30 * time.Millisecond
			health := gitrest.NewHealthWithBounds(10*time.Millisecond, time.Minute)
			client = gitrest.NewLockClient(
				server.URL,
				"shared-secret",
				&http.Client{},
				lockTimeout,
				gitrest.WithHealth(health),
			)
			for i := 0; i < 3; i++ {
				_, err := client.TakeLock(ctx, "25 Tasks/Name.md", gitrest.LockRequest{
					LockID: "lock-1",
				})
				Expect(err).To(BeNil())
			}
			stalled, _ := health.Stalled()
			Expect(stalled).To(BeTrue())
		})
	})
})
