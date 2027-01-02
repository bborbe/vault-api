// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/bborbe/vault/pkg/domain"

	"github.com/bborbe/vault-api/pkg/rules"
)

// uuidPattern matches the canonical 8-4-4-4-12 UUID a claude session id carries.
// A non-UUID display name is not protected: the cleanup sweep is allowed to
// rebind or clear it.
var uuidPattern = regexp.MustCompile(
	`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`,
)

// tdrDecisionFields are the frontmatter keys only the Boss may write on a
// Trading Decision Record. A generic field PATCH must not become the write that
// bypasses the TDR gate.
var tdrDecisionFields = []string{
	"status", "decision_status", "selected_option", "reviewed", "reviewed_date",
}

// applyPatchGuards runs every guard the collapsed PATCH path must enforce, in
// the order a caller can act on: page-type guards first (nothing is written),
// then value guards. It answers the refusal itself and reports whether the
// handler should go on to write. On success it also applies the flag rule (see
// applyFlagRule), which is the one mutation a guard performs.
func applyPatchGuards(
	w http.ResponseWriter,
	request map[string]any,
	doc *document,
	now time.Time,
) bool {
	if !guardSessionImmutability(w, request, *doc) {
		return false
	}
	if !guardDeferDate(w, request, *doc, now) {
		return false
	}
	if !guardCompleteGate(w, request, *doc) {
		return false
	}
	applySessionHostRule(request, doc.frontmatter["claude_session_id"], doc.clear)
	applyFlagRule(request, doc.frontmatter["status"], doc.clear, now)
	return true
}

// applySessionHostRule keeps `claude_session_host` describing the session the page
// names, in the same write as the change that would break the pair:
//
//   - a blank or null host is a removal, because an unknown host is an absent key;
//   - a page left without a session id carries no host, whatever the request says;
//   - a changed id drops the recorded host unless the request names the new one.
//
// Writing the same id again keeps the host. Shared by the task and entity guards
// and by create, which has no page yet and passes a nil session id.
func applySessionHostRule(fields map[string]any, pageSessionID any, clearFn func(key string)) {
	host, hostSupplied := fields["claude_session_host"]
	if hostSupplied && (host == nil || host == "") {
		delete(fields, "claude_session_host")
		clearFn("claude_session_host")
		hostSupplied = false
	}
	current, _ := pageSessionID.(string)
	next := current
	if raw, present := fields["claude_session_id"]; present {
		next, _ = raw.(string)
	}
	switch {
	case next == "":
		if hostSupplied || current != "" {
			delete(fields, "claude_session_host")
			clearFn("claude_session_host")
		}
	case next != current && !hostSupplied:
		clearFn("claude_session_host")
	}
}

// applyFlagRule completes a PATCH that carries `flag`, so that everything the
// flag implies lands in the same page write. Shared by the task and entity
// guards. It edits the request, whose keys the handler writes afterwards.
//
// The board is the operator (the API carries only the shared gateway secret), so
// a flag write records operator provenance rather than trusting the caller to
// send it, and an operator flag also sets `running`, overriding a `running:
// false` in the same request. Removing the flag removes its provenance and
// leaves `running` as the request says, or untouched when it says nothing.
func applyFlagRule(
	request map[string]any,
	pageStatus any,
	clearFn func(key string),
	now time.Time,
) {
	value, present := request["flag"]
	if !present {
		return
	}
	// flagTruthy fails closed: a value it does not understand keeps provenance.
	if !flagTruthy(value) {
		for _, key := range []string{"flag_set_by", "flag_set_at"} {
			delete(request, key)
			clearFn(key)
		}
		return
	}
	if _, supplied := request["flag_set_by"]; !supplied {
		request["flag_set_by"] = "operator"
	}
	if _, supplied := request["flag_set_at"]; !supplied {
		request["flag_set_at"] = now
	}
	setRunningIfOperatorFlagged(request, pageStatus)
	if resultingStatusTerminal(request, pageStatus) {
		// The page may still carry `running: true` from before it finished.
		delete(request, "running")
		clearFn("running")
	}
}

// setRunningIfOperatorFlagged sets `running: true` on fields that carry an
// operator flag: a `flag` the index reads as set (bool true, "true" or "yes")
// with `flag_set_by` operator or legacy. Any other provenance is agent-set or
// unrecorded and leaves `running` as sent.
//
// A completed or aborted page never carries `running`, so there the flag is
// written without it and a `running: true` in the same write is dropped. The
// resulting status decides: the one in fields, else pageStatus. `hold` is not
// terminal and does get `running`.
func setRunningIfOperatorFlagged(fields map[string]any, pageStatus any) {
	written := domain.NewFrontmatterMap(fields)
	if !written.GetBool("flag") {
		return
	}
	if setBy := fields["flag_set_by"]; setBy != "operator" && setBy != "legacy" {
		return
	}
	if resultingStatusTerminal(fields, pageStatus) {
		if written.GetBool("running") {
			delete(fields, "running")
		}
		return
	}
	fields["running"] = true
}

// resultingStatusTerminal reports whether the page is completed or aborted after
// this write: the status in fields decides, else pageStatus.
func resultingStatusTerminal(fields map[string]any, pageStatus any) bool {
	status := pageStatus
	if changed, ok := fields["status"]; ok {
		status = changed
	}
	normalized, ok := domain.NormalizeTaskStatus(fmt.Sprint(status))
	return ok && isTerminalTaskStatus(normalized)
}

// guardTDRDecisionFields refuses a write to a decision field on a page the vault
// treats as a Trading Decision Record. The Boss writes those through the ack
// flow, never through a field PATCH.
func guardTDRDecisionFields(w http.ResponseWriter, request map[string]any, doc document) bool {
	if !isTDRPage(doc) {
		return true
	}
	for _, key := range tdrDecisionFields {
		if _, present := request[key]; present {
			writeRefusalError(w, rules.RefuseTDRDecisionField(key), doc.item.Path)
			return false
		}
	}
	return true
}

// isTDRPage reports whether the page is a Trading Decision Record, by the
// frontmatter type or by the decisions directory.
func isTDRPage(doc document) bool {
	if pageType, ok := doc.frontmatter["type"].(string); ok &&
		pageType == "Trading Decision Record" {
		return true
	}
	return strings.Contains(doc.item.Path, "40 Decisions/TDR ")
}

// guardSessionImmutability refuses to overwrite a non-empty valid UUID with a
// different value. The dead-vs-peer decision stays in vault-ui's cleanup sweep;
// the API only refuses the unsafe overwrite.
func guardSessionImmutability(w http.ResponseWriter, request map[string]any, doc document) bool {
	raw, present := request["claude_session_id"]
	if !present {
		return true
	}
	current, _ := doc.frontmatter["claude_session_id"].(string)
	next, _ := raw.(string)
	if uuidPattern.MatchString(current) && next != current {
		writeRefusalError(w, rules.RefuseSessionOverwrite(current, next), doc.item.Path)
		return false
	}
	return true
}

// guardDeferDate refuses a missing or past defer date. A status hold alongside a
// defer date is allowed: hold means paused and defer_date is a hide-until
// visibility gate, so the two are orthogonal.
func guardDeferDate(
	w http.ResponseWriter,
	request map[string]any,
	doc document,
	now time.Time,
) bool {
	return resolveDeferHold(w, request, doc.item.Path, now)
}

// resolveDeferHold refuses a past/missing defer date supplied by the request.
// It returns false when it refused (the response is already written). Shared by
// the task and entity guards so the two paths cannot drift.
func resolveDeferHold(
	w http.ResponseWriter,
	request map[string]any,
	path string,
	now time.Time,
) bool {
	rawDefer, deferPresent := request["defer_date"]
	if !deferPresent {
		return true
	}
	value, _ := rawDefer.(string)
	if value == "" {
		return true
	}
	date, valid := parseDate(value)
	if !valid || date.Before(now.Truncate(24*time.Hour)) {
		writeRefusalError(w, rules.RefuseDeferDate(value), path)
		return false
	}
	return true
}

// guardCompleteGate refuses a write that sets status: completed unless the task's
// Success Criteria are all ticked and an evidence section exists. It reads the
// body, which is where the boxes live.
//
// An agent task (frontmatter task_type non-empty) that carries no Success
// Criteria section is exempt from the evidence-section requirement: the
// controller's result writer completes it from the agent's own result sections
// (## Result / ## Review / ## Verdict), so demanding "# Results" or
// "# Pull Requests" refused every agent result with complete_gate_failed and
// left the task in ai_review to be re-triggered. A page with a Success Criteria
// section keeps the full gate, and a page without task_type keeps it too.
func guardCompleteGate(w http.ResponseWriter, request map[string]any, doc document) bool {
	raw, present := request["status"]
	if !present {
		return true
	}
	value, _ := raw.(string)
	if value != string(domain.TaskStatusCompleted) {
		return true
	}
	body := pageBody(string(doc.raw))
	if replaced, ok := request["body"].(string); ok {
		body = replaced
	}
	if completeGateOpen(body, isAgentTask(doc.frontmatter)) {
		writeRefusalError(w, rules.RefuseCompleteGate(), doc.item.Path)
		return false
	}
	return true
}

// isAgentTask reports whether the page is an agent task: its frontmatter
// carries a non-empty task_type (pr-review, github-release, ...). A page
// without task_type is a human page and keeps the full complete gate.
func isAgentTask(frontmatter map[string]any) bool {
	raw, present := frontmatter["task_type"]
	if !present {
		return false
	}
	value, ok := raw.(string)
	return ok && strings.TrimSpace(value) != ""
}

// completeGateOpen reports whether the complete gate refuses: an open box or a
// missing evidence section. It counts the Success Criteria boxes only, so a
// checkbox elsewhere in the body neither passes nor fails the gate.
//
// agentTask is the page's frontmatter verdict (see isAgentTask). An agent task
// with no Success Criteria section is not gated on an evidence section; every
// other page (a Success Criteria section present, or no task_type) keeps the
// evidence-section requirement.
func completeGateOpen(body string, agentTask bool) bool {
	hasCriteria := hasMarkdownSection(body, "# Success Criteria")
	if hasCriteria {
		section := markdownSection(body, "# Success Criteria")
		for _, line := range strings.Split(section, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "- [ ]") || strings.HasPrefix(trimmed, "- [/]") {
				return true
			}
		}
	}
	if agentTask && !hasCriteria {
		return false
	}
	return !strings.Contains(body, "# Results") && !strings.Contains(body, "# Pull Requests")
}

// hasMarkdownSection reports whether the body carries an H1 heading line that
// equals heading. markdownSection returns an empty string both for a missing
// heading and for a present-but-empty section, so presence needs its own test.
func hasMarkdownSection(body, heading string) bool {
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == heading {
			return true
		}
	}
	return false
}

// markdownSection returns the text under the given heading up to the next H1.
func markdownSection(body, heading string) string {
	lines := strings.Split(body, "\n")
	var out strings.Builder
	inSection := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			if inSection {
				break
			}
			inSection = trimmed == heading
			continue
		}
		if inSection {
			out.WriteString(line)
			out.WriteString("\n")
		}
	}
	return out.String()
}

// parseDate parses a defer date as a bare ISO date or an RFC3339 instant.
func parseDate(value string) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02", time.RFC3339} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}
