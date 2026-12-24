// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"regexp"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("cutProgressSection", func() {
	// The rule as a single expression over the whole page. The served hash is
	// compared across releases, so the fast search must find exactly what it finds.
	reference := regexp.MustCompile(`(?m)^# Progress\s*\n`)

	DescribeTable("finds the heading the reference expression finds",
		func(text string) {
			body, ok := cutProgressSection(text)
			loc := reference.FindStringIndex(text)
			Expect(ok).To(Equal(loc != nil))
			if loc != nil {
				Expect(body).To(Equal(progressBodyEnd(text[loc[1]:])))
			}
		},
		Entry("empty page", ""),
		Entry("no heading", "# Tasks\n\n- [ ] x\n"),
		Entry("heading first", "# Progress\n- a\n"),
		Entry("heading later", "intro\n\n# Progress\n\n\n- a\n# Next\n"),
		Entry("trailing blanks and CRLF", "x\n# Progress \t\r\n- a\r\n"),
		Entry("no newline after the heading", "x\n# Progress"),
		Entry("only spaces after the heading", "x\n# Progress  "),
		Entry("sub-heading only", "## Progress\n- a\n"),
		Entry("mid-line mention, then the heading", "see # Progress\n# Progress\n- a\n"),
		Entry("longer heading, then the heading", "# Progress Log\n- a\n# Progress\n- b\n"),
		Entry("suffix without a space", "# Progressive\n- a\n"),
		Entry("indented", " # Progress\n- a\n"),
		Entry("two headings", "# Progress\n- a\n# Progress\n- b\n"),
		Entry("doubled literal", "# Progress# Progress\n- a\n"),
	)
})
