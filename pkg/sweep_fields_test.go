// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// The golden values below were produced by the CONSUMER's own implementation —
// `claude-supervisor/pkg/sweepgate.ProgressHash` and `.CheckboxCount` at
// `feat/sweepgate-reads-vault-api` (`40cbedeb5`) — not by the code under test.
//
// That is the point: these two functions are a port, and the sweep compares its
// own reading of a page against the one this service serves. A divergence does
// not raise an error, it silently changes a stall verdict, so the expected values
// have to come from the other side of the boundary. Regenerate them by running
// the consumer's functions over the same bodies if the sweep's rule is ever
// deliberately changed.
var _ = Describe("sweep field derivations", func() {
	type fixture struct {
		name, body, hash, met string
	}

	// describe is the fixture's own name in the failure message.
	describe := func(f fixture) string {
		return "body " + f.name
	}

	fixtures := []fixture{
		{
			name: "plain",
			body: "# Progress\n\n- 2026-12-01: did a thing\n",
			hash: "df1f972db593c0bc",
			met:  "—",
		},
		{
			// A `## ` sub-heading is section content, not the section's end: a
			// Progress section built from sub-headings is the common shape, and
			// cutting at the first `##` would freeze the hash after the first one.
			name: "subheading stays inside the section",
			body: "# Progress\n## Sub\n- 2026-12-01: x\n# Next\nfoo\n",
			hash: "d5badb757863353c",
			met:  "—",
		},
		{
			// A `# ` line inside a fenced block is shell output, not a heading.
			// Reading it as the section's end freezes the hash, so every later
			// append — the documented recovery from a stalled row — leaves the
			// stall signal unmoved.
			name: "a fenced # line does not end the section",
			body: "# Progress\n```\n# not a heading\n```\n- 2026-12-01: y\n# Out of Scope\nz\n",
			hash: "9978f58d5938d0ac",
			met:  "—",
		},
		{
			name: "no progress section hashes the empty string",
			body: "no progress here\n",
			hash: "e3b0c44298fc1c14",
			met:  "—",
		},
		{
			// Same hash as the absent section, deliberately: "the section never
			// existed" and "the section never moved" are the same signal.
			name: "empty progress section",
			body: "# Progress\n",
			hash: "e3b0c44298fc1c14",
			met:  "—",
		},
		{
			// One ticked, one open, one partial — the partial counts as a box but
			// not as ticked, so 1/3. The struck row is retired and excluded.
			name: "boxes: ticked, open, partial, struck",
			body: "# Progress\n\n- [x] one\n- [ ] two\n- [/] three\n- [ ] ~~[[Struck]]~~\n",
			hash: "9638b4f7e38fa1b1",
			met:  "1/3",
		},
		{
			// The tally is whole-page, so boxes outside Progress count.
			name: "boxes outside the progress section still count",
			body: "# Tasks\n- [x] a\n- [ ] b\n",
			hash: "e3b0c44298fc1c14",
			met:  "1/2",
		},
		{
			name: "empty body",
			body: "",
			hash: "e3b0c44298fc1c14",
			met:  "—",
		},
	}

	for _, f := range fixtures {
		f := f
		It("derives the consumer's values for "+describe(f), func() {
			Expect(vaultapi.ProgressHash(f.body)).To(Equal(f.hash),
				"progress hash of %s", describe(f))
			Expect(vaultapi.CheckboxCount(f.body, "")).To(Equal(f.met),
				"checkbox tally of %s", describe(f))
		})
	}
})
