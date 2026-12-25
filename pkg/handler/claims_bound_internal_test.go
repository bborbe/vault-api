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

// blockingRefClient holds every call until its context ends, standing in for a
// git-rest claim call that never answers inside the handler bound.
type blockingRefClient struct {
	canceled bool
}

func (b *blockingRefClient) PutClaimRef(
	ctx context.Context,
	_ string,
	_ gitrest.ClaimRefRequest,
) (gitrest.ClaimRef, error) {
	<-ctx.Done()
	b.canceled = true
	return gitrest.ClaimRef{}, ctx.Err()
}

func (b *blockingRefClient) ListClaimRefs(
	ctx context.Context,
	_ string,
) ([]gitrest.ClaimRef, error) {
	<-ctx.Done()
	b.canceled = true
	return nil, ctx.Err()
}

func (b *blockingRefClient) DeleteClaimRef(ctx context.Context, _ string, _ string) error {
	<-ctx.Done()
	b.canceled = true
	return ctx.Err()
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

	It("cancels a stuck claim write at ClaimDeps.Timeout", func() {
		refs := &blockingRefClient{}
		deps := ClaimDeps{
			Refs:    refs,
			Clock:   libtime.NewCurrentDateTime(),
			Timeout: libtime.Duration(50 * time.Millisecond),
		}
		scope := func(_ *http.Request) (ClaimScope, bool) {
			return NewClaimScope("task", "task-1", "claims/task/task-1"), true
		}
		r := mux.NewRouter()
		r.Path("/api/v1/tasks/{id}/claim").Methods(http.MethodPost).
			HandlerFunc(AcquireClaimHandler(deps, scope))
		rec := httptest.NewRecorder()
		start := time.Now()
		r.ServeHTTP(
			rec,
			httptest.NewRequest(
				http.MethodPost,
				"/api/v1/tasks/task-1/claim",
				bytes.NewBufferString(`{"holder":"nukedev","ttl_seconds":300}`),
			),
		)
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second))
		Expect(rec.Code).To(Equal(http.StatusInternalServerError))
		Expect(rec.Body.String()).To(ContainSubstring("claim_read_failed"))
		Expect(refs.canceled).To(BeTrue())
	})
})
