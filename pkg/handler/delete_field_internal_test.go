// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The DELETE field allowlist is a decision, not a default: every key here is one
// somebody chose to admit or refuse, so this table is where the boundary is
// written down. It exists because `running` was refused by accident — it was
// collateral in a switch that was never enumerated for it — and the row that
// carries `running` could not be finished through the API as a result.
var _ = Describe("clearableField", func() {
	DescribeTable("admits exactly the clearable keys",
		func(key string, want bool) {
			Expect(clearableField(key)).To(Equal(want))
		},
		// The session fields the cleanup sweep clears.
		Entry("claude_session_id", "claude_session_id", true),
		Entry("claude_session_started", "claude_session_started", true),
		// The board's liveness bit: written when a row starts, cleared when it
		// finishes or aborts.
		Entry("running", "running", true),

		// The row's lifecycle position — moved only by the typed routes that
		// validate the transition.
		Entry("status", "status", false),
		Entry("phase", "phase", false),
		Entry("task_identifier", "task_identifier", false),
		// The approval record — approval is a verb, never a field clear.
		Entry("approved_by", "approved_by", false),
		Entry("approved_at", "approved_at", false),
		// TDR decision fields — Boss-only.
		Entry("decision_status", "decision_status", false),
		Entry("selected_option", "selected_option", false),
		Entry("reviewed", "reviewed", false),
		Entry("reviewed_date", "reviewed_date", false),
		// A plausible-but-unwanted candidate: clearing an assignee through this
		// route would silently unown a row, so it stays refused.
		Entry("assignee", "assignee", false),

		Entry("an empty key", "", false),
		Entry("an unknown key", "not_a_real_field", false),
	)
})
