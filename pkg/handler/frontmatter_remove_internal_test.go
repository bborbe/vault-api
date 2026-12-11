// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("removeFrontmatterKeys", func() {
	ctx := context.Background()

	It("removes a scalar key and leaves every other line byte-identical", func() {
		in := "---\nstatus: in_progress\nphase: execution\nrunning: true\ntask_identifier: abc\n---\n\nBody\n"
		out, err := removeFrontmatterKeys(ctx, []byte(in), []string{"running"})
		Expect(err).To(BeNil())
		Expect(string(out)).To(Equal(
			"---\nstatus: in_progress\nphase: execution\ntask_identifier: abc\n---\n\nBody\n",
		))
	})

	It("removes an indented multi-line value whole", func() {
		in := "---\nstatus: in_progress\ngoals:\n    - '[[One]]'\n    - '[[Two]]'\nphase: execution\n---\n\nBody\n"
		out, err := removeFrontmatterKeys(ctx, []byte(in), []string{"goals"})
		Expect(err).To(BeNil())
		Expect(string(out)).To(Equal(
			"---\nstatus: in_progress\nphase: execution\n---\n\nBody\n",
		))
	})

	It("does not confuse a key with another key that shares its prefix", func() {
		in := "---\nstatus: in_progress\nstatus_detail: kept\n---\n\nBody\n"
		out, err := removeFrontmatterKeys(ctx, []byte(in), []string{"status"})
		Expect(err).To(BeNil())
		Expect(string(out)).To(Equal("---\nstatus_detail: kept\n---\n\nBody\n"))
	})

	It("is a no-op when the key is absent", func() {
		in := "---\nstatus: in_progress\n---\n\nBody\n"
		out, err := removeFrontmatterKeys(ctx, []byte(in), []string{"running"})
		Expect(err).To(BeNil())
		Expect(string(out)).To(Equal(in))
	})

	It("preserves the body exactly, including a blank line and trailing content", func() {
		in := "---\nrunning: true\n---\n\n# Heading\n\ntext\n"
		out, err := removeFrontmatterKeys(ctx, []byte(in), []string{"running"})
		Expect(err).To(BeNil())
		Expect(string(out)).To(Equal("---\n---\n\n# Heading\n\ntext\n"))
	})

	It("errors when the content has no frontmatter block", func() {
		_, err := removeFrontmatterKeys(ctx, []byte("no frontmatter here\n"), []string{"running"})
		Expect(err).ToNot(BeNil())
	})

	It("errors when the frontmatter has no closing fence", func() {
		_, err := removeFrontmatterKeys(ctx, []byte("---\nrunning: true\n"), []string{"running"})
		Expect(err).ToNot(BeNil())
	})

	// Regression: a frontmatter-only file whose closing fence is the last byte
	// used to panic, because the block helper appends a newline and the body was
	// sliced at the extended length.
	It("handles a frontmatter-only file with no trailing newline", func() {
		out, err := removeFrontmatterKeys(
			ctx,
			[]byte("---\nrunning: true\n---"),
			[]string{"running"},
		)
		Expect(err).To(BeNil())
		Expect(string(out)).To(Equal("---\n---\n"))
	})

	It("handles a frontmatter-only file with a trailing newline", func() {
		out, err := removeFrontmatterKeys(
			ctx,
			[]byte("---\nrunning: true\n---\n"),
			[]string{"running"},
		)
		Expect(err).To(BeNil())
		Expect(string(out)).To(Equal("---\n---\n"))
	})
})
