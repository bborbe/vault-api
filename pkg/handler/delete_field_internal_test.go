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
	DescribeTable(
		"admits exactly the clearable keys",
		func(key string, frontmatter map[string]any, want bool) {
			Expect(clearableField(key, frontmatter)).To(Equal(want))
		},
		// The session fields the cleanup sweep clears.
		Entry("claude_session_id", "claude_session_id", nil, true),
		Entry("claude_session_started", "claude_session_started", nil, true),
		// The board's liveness bit: written when a row starts, cleared when it
		// finishes or aborts.
		Entry("running", "running", nil, true),
		// The operator's picked marker: the board that sets it must be able to
		// take it back, and the clear cascades its provenance.
		Entry("flag", "flag", map[string]any{"flag": true}, true),
		Entry("flag on an unflagged page", "flag", nil, true),
		// The scheduling dates: the board's defer drops a stale planned_date, and
		// none of the three carries lifecycle, approval or TDR meaning.
		Entry("planned_date", "planned_date", nil, true),
		Entry("defer_date", "defer_date", nil, true),
		Entry("due_date", "due_date", nil, true),

		// Provenance goes only with the flag: a standalone clear under a truthy
		// flag would leave a flag no reader can attribute.
		Entry(
			"flag_set_by under a truthy flag",
			"flag_set_by",
			map[string]any{"flag": true},
			false,
		),
		Entry(
			"flag_set_at under a truthy flag",
			"flag_set_at",
			map[string]any{"flag": true},
			false,
		),
		Entry(
			"flag_set_by under the string form of a truthy flag",
			"flag_set_by",
			map[string]any{"flag": "true"},
			false,
		),
		Entry("flag_set_by with no flag", "flag_set_by", map[string]any{}, true),
		Entry("flag_set_at with flag false", "flag_set_at", map[string]any{"flag": false}, true),
		// An unrecognised representation fails closed: the gate cannot read it,
		// so it must not read it as "unflagged".
		Entry("flag_set_by under a numeric flag", "flag_set_by", map[string]any{"flag": 1}, false),
		Entry(
			"flag_set_by under a map flag",
			"flag_set_by",
			map[string]any{"flag": map[string]any{}},
			false,
		),

		// The row's lifecycle position — moved only by the typed routes that
		// validate the transition.
		Entry("status", "status", nil, false),
		Entry("phase", "phase", nil, false),
		Entry("task_identifier", "task_identifier", nil, false),
		// The approval record — approval is a verb, never a field clear.
		Entry("approved_by", "approved_by", nil, false),
		Entry("approved_at", "approved_at", nil, false),
		// TDR decision fields — Boss-only.
		Entry("decision_status", "decision_status", nil, false),
		Entry("selected_option", "selected_option", nil, false),
		Entry("reviewed", "reviewed", nil, false),
		Entry("reviewed_date", "reviewed_date", nil, false),
		// A plausible-but-unwanted candidate: clearing an assignee through this
		// route would silently unown a row, so it stays refused.
		Entry("assignee", "assignee", nil, false),

		Entry("an empty key", "", nil, false),
		Entry("an unknown key", "not_a_real_field", nil, false),
	)
})
