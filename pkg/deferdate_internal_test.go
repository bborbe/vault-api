// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"time"

	"github.com/bborbe/vault-cli/pkg/domain"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("zone-less defer_date", func() {
	It("parses a zone-less defer_date in the host zone even when time.Local is UTC", func() {
		originalLocal := time.Local
		time.Local = time.UTC
		DeferCleanup(func() { time.Local = originalLocal })

		berlin, err := time.LoadLocation("Europe/Berlin")
		Expect(err).To(BeNil())
		originalHost := hostLocation
		hostLocation = func() *time.Location { return berlin }
		DeferCleanup(func() { hostLocation = originalHost })

		cet := parseZoneLessDeferDate("2026-12-19T06:00:00", hostLocation())
		Expect(cet).NotTo(BeNil())
		Expect(cet.Format(time.RFC3339)).To(Equal("2026-12-19T06:00:00+01:00"))

		cest := parseZoneLessDeferDate("2026-07-01T06:00:00", hostLocation())
		Expect(cest).NotTo(BeNil())
		Expect(cest.Format(time.RFC3339)).To(Equal("2026-07-01T06:00:00+02:00"))

		withFraction := parseZoneLessDeferDate("2026-12-19T06:00:00.520437", hostLocation())
		Expect(withFraction).NotTo(BeNil())
		Expect(withFraction.Format(time.RFC3339Nano)).To(Equal("2026-12-19T06:00:00.520437+01:00"))

		task := domain.NewTask(
			map[string]any{"defer_date": "2026-12-19T06:00:00"},
			domain.FileMetadata{},
			domain.Content(""),
		)
		projected := deferDate(task)
		Expect(projected).NotTo(BeNil())
		Expect(projected.Format(time.RFC3339)).To(Equal("2026-12-19T06:00:00+01:00"))
		Expect(deferDateInvalid(task)).To(BeFalse())
	})

	It("recognises only zone-less ISO datetimes as zone-less", func() {
		Expect(isZoneLessDeferDate("2026-12-19T06:00:00")).To(BeTrue())
		Expect(isZoneLessDeferDate("2026-12-19T06:00")).To(BeTrue())
		Expect(isZoneLessDeferDate("2026-12-19T06:00:00Z")).To(BeFalse())
		Expect(isZoneLessDeferDate("2026-12-19T06:00:00+01:00")).To(BeFalse())
		Expect(isZoneLessDeferDate("2026-12-19")).To(BeFalse())
		Expect(isZoneLessDeferDate("")).To(BeFalse())
	})
})
