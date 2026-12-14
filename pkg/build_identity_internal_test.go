// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"runtime/debug"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("buildIdentityFrom", func() {
	settings := func(revision, modified string) []debug.BuildSetting {
		return []debug.BuildSetting{
			{Key: "vcs.revision", Value: revision},
			{Key: "vcs.modified", Value: modified},
		}
	}

	It("combines the tag with the commit of a clean build", func() {
		Expect(
			buildIdentityFrom("v0.75.0", settings("abc123", "false")),
		).To(Equal("v0.75.0+abc123"))
	})

	It("tells two untagged builds of different commits apart", func() {
		Expect(buildIdentityFrom("dev", settings("abc123", "false"))).
			NotTo(Equal(buildIdentityFrom("dev", settings("def456", "false"))))
	})

	It("has no identity for a build from a modified tree", func() {
		Expect(buildIdentityFrom("dev", settings("abc123", "true"))).To(BeEmpty())
	})

	It("has no identity without a VCS stamp", func() {
		Expect(buildIdentityFrom("v0.75.0", nil)).To(BeEmpty())
	})
})
