// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("Lock liveness", func() {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	DescribeTable("LockLive",
		func(lockID, validUntil string, at time.Time, want bool) {
			Expect(vaultapi.LockLive(lockID, validUntil, at)).To(Equal(want))
		},
		Entry(
			"empty lock_id with valid_until is not live",
			"", "2026-12-24T12:05:00Z", now, false,
		),
		Entry(
			"empty lock_id with no valid_until is not live",
			"", "", now, false,
		),
		Entry(
			"future valid_until is live",
			"lock-1", "2026-12-24T12:05:00Z", now, true,
		),
		Entry(
			"exactly valid_until + 2m == now is live",
			"lock-1", "2026-12-24T11:58:00Z", now, true,
		),
		Entry(
			"one second past valid_until + 2m is not live",
			"lock-1", "2026-12-24T11:57:59Z", now, false,
		),
		Entry(
			"absent valid_until with lock_id is live",
			"lock-1", "", now, true,
		),
		Entry(
			"unparseable valid_until with lock_id is live",
			"lock-1", "not-a-time", now, true,
		),
	)
})
