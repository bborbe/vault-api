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

	It("falls back to the release tag without a VCS stamp", func() {
		// A goreleaser build carries no VCS stamp; its link-time tag is the identity.
		Expect(buildIdentityFrom("v0.75.0", nil)).To(Equal("v0.75.0"))
	})

	It("keeps the release tag when the build tree is dirty", func() {
		// A goreleaser build reports vcs.modified=true; the tag is still the identity.
		Expect(buildIdentityFrom("v0.77.1", settings("abc123", "true"))).To(Equal("v0.77.1"))
	})

	It("has no identity for a dev build without a VCS stamp", func() {
		Expect(buildIdentityFrom("dev", nil)).To(BeEmpty())
		Expect(buildIdentityFrom("", nil)).To(BeEmpty())
	})
})
