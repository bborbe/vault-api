// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("frontmatterWikilinkTargets", func() {
	It("returns every wikilink target the frontmatter values carry, deduplicated", func() {
		targets := frontmatterWikilinkTargets(map[string]any{
			"goals":  []any{"[[A]]", "[[B]]"},
			"topics": []any{"[[A]]", "[[C|alias]]"},
			"status": "in_progress",
		})
		Expect(targets).To(Equal([]string{"A", "B", "C"}))
	})

	It("drops an anchor or alias suffix from the target", func() {
		targets := frontmatterWikilinkTargets(map[string]any{
			"parent": "[[Foo#anchor]]",
		})
		Expect(targets).To(Equal([]string{"Foo"}))
	})

	It("returns an empty slice when no frontmatter value carries a wikilink", func() {
		targets := frontmatterWikilinkTargets(map[string]any{
			"status": "in_progress",
		})
		Expect(targets).To(Equal([]string{}))
	})
})
