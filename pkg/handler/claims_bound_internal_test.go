// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/gitrest"
)

// blockingRefClient holds the configured calls until their context ends,
// standing in for a git-rest claim call that never answers inside the handler
// bound.
type blockingRefClient struct {
	blockList   bool
	blockPut    bool
	blockDelete bool
	canceled    bool
}

func (b *blockingRefClient) PutClaimRef(
	ctx context.Context,
	_ string,
	_ gitrest.ClaimRefRequest,
) (gitrest.ClaimRef, error) {
	if b.blockPut {
		<-ctx.Done()
		b.canceled = true
		return gitrest.ClaimRef{}, ctx.Err()
	}
	return gitrest.ClaimRef{Ref: "refs/claims/task/task-1", SHA: "sha-from-git-rest"}, nil
}

func (b *blockingRefClient) ListClaimRefs(
	ctx context.Context,
	_ string,
) ([]gitrest.ClaimRef, error) {
	if b.blockList {
		<-ctx.Done()
		b.canceled = true
		return nil, ctx.Err()
	}
	return nil, nil
}

func (b *blockingRefClient) DeleteClaimRef(ctx context.Context, _ string, _ string) error {
	if b.blockDelete {
		<-ctx.Done()
		b.canceled = true
		return ctx.Err()
	}
	return nil
}

var _ = Describe("Claim write bound", func() {
	It("keeps the claim write bound inside the executor's 30 s claim timeout", func() {
		Expect(ClaimWriteTimeout).To(BeNumerically("<", 30*time.Second))
		Expect(
			ClaimWriteTimeout + claimWriteDeadlineMargin,
		).To(BeNumerically("<=", 30*time.Second))
		Expect(claimWriteBound(0)).To(Equal(ClaimWriteTimeout))
		Expect(
			claimWriteBound(libtime.Duration(50 * time.Millisecond)),
		).To(Equal(50 * time.Millisecond))
	})

	scope := func(_ *http.Request) (ClaimScope, bool) {
		return NewClaimScope("task", "task-1", "claims/task/task-1"), true
	}

	serve := func(refs *blockingRefClient, method, target, body string) (*httptest.ResponseRecorder, time.Duration) {
		deps := ClaimDeps{
			Refs:    refs,
			Clock:   libtime.NewCurrentDateTime(),
			Timeout: libtime.Duration(50 * time.Millisecond),
		}
		r := mux.NewRouter()
		api := r.PathPrefix("/api/v1").Subrouter()
		api.Path("/tasks/{id}/claim").Methods(http.MethodPost).
			HandlerFunc(AcquireClaimHandler(deps, scope))
		api.Path("/tasks/{id}/claim/renew").Methods(http.MethodPost).
			HandlerFunc(RenewClaimHandler(deps, scope))
		api.Path("/tasks/{id}/claim").Methods(http.MethodDelete).
			HandlerFunc(ReleaseClaimHandler(deps, scope))
		rec := httptest.NewRecorder()
		start := time.Now()
		api.ServeHTTP(
			rec,
			httptest.NewRequest(method, target, bytes.NewBufferString(body)),
		)
		return rec, time.Since(start)
	}

	DescribeTable("cancels a stuck claim write at ClaimDeps.Timeout",
		func(refs *blockingRefClient, method, target, body, want string) {
			rec, elapsed := serve(refs, method, target, body)
			Expect(elapsed).To(BeNumerically("<", 2*time.Second))
			Expect(rec.Code).To(Equal(http.StatusInternalServerError))
			Expect(rec.Body.String()).To(ContainSubstring(want))
			Expect(refs.canceled).To(BeTrue())
		},
		Entry(
			"acquire listing",
			&blockingRefClient{blockList: true},
			http.MethodPost,
			"/api/v1/tasks/task-1/claim",
			`{"holder":"nukedev","ttl_seconds":300}`,
			"claim_read_failed",
		),
		Entry(
			"acquire push",
			&blockingRefClient{blockPut: true},
			http.MethodPost,
			"/api/v1/tasks/task-1/claim",
			`{"holder":"nukedev","ttl_seconds":300}`,
			"claim_write_failed",
		),
		Entry(
			"renew listing",
			&blockingRefClient{blockList: true},
			http.MethodPost,
			"/api/v1/tasks/task-1/claim/renew",
			`{"holder":"nukedev","lease_token":"tok"}`,
			"claim_read_failed",
		),
		Entry(
			"release delete",
			&blockingRefClient{blockDelete: true},
			http.MethodDelete,
			"/api/v1/tasks/task-1/claim",
			`{"lease_token":"tok"}`,
			"claim_write_failed",
		),
	)
})
