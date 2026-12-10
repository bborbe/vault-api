// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/bborbe/vault-cli/pkg/domain"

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
// handler should go on to write. On success it also stamps the flag provenance
// the write needs, which is the one mutation a guard performs.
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
	// Flag provenance: the board is the operator (the API carries only the shared
	// gateway secret), so a flag write records operator provenance rather than
	// trusting the caller to send it.
	if _, present := request["flag"]; present {
		doc.set("flag_set_by", "operator")
		doc.set("flag_set_at", now)
	}
	return true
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

// guardDeferDate refuses a missing or past defer date, and refuses a hold status
// alongside a defer date (a deferred task stays in_progress).
func guardDeferDate(
	w http.ResponseWriter,
	request map[string]any,
	doc document,
	now time.Time,
) bool {
	return resolveDeferHold(w, request, doc.frontmatter, doc.item.Path, now)
}

// resolveDeferHold refuses a past/missing defer date and a hold status alongside a
// defer date, resolving each side from the request or the file. It returns false
// when it refused (the response is already written). Shared by the task and
// entity guards so the two paths cannot drift.
func resolveDeferHold(
	w http.ResponseWriter,
	request map[string]any,
	frontmatter map[string]any,
	path string,
	now time.Time,
) bool {
	rawDefer, deferPresent := request["defer_date"]
	rawStatus, statusPresent := request["status"]
	if !deferPresent && !statusPresent {
		return true
	}
	hasDefer, ok := hasEffectiveDefer(w, rawDefer, deferPresent, frontmatter, path, now)
	if !ok {
		return false
	}
	status := ""
	if statusPresent {
		status, _ = rawStatus.(string)
	} else {
		status, _ = frontmatter["status"].(string)
	}
	if canonicalGoalStatus(status) == string(domain.TaskStatusHold) && hasDefer {
		writeRefusalError(w, rules.RefuseHoldWithDeferDate(), path)
		return false
	}
	return true
}

// hasEffectiveDefer reports whether a defer_date is in effect, validating a
// request-supplied one. ok=false means the date is invalid and the caller refuses.
func hasEffectiveDefer(
	w http.ResponseWriter,
	rawDefer any,
	deferPresent bool,
	frontmatter map[string]any,
	path string,
	now time.Time,
) (bool, bool) {
	if !deferPresent {
		existing, _ := frontmatter["defer_date"].(string)
		return existing != "", true
	}
	value, _ := rawDefer.(string)
	if value == "" {
		return false, true
	}
	date, valid := parseDate(value)
	if !valid || date.Before(now.Truncate(24*time.Hour)) {
		writeRefusalError(w, rules.RefuseDeferDate(value), path)
		return false, false
	}
	return true, true
}

// guardCompleteGate refuses a write that sets status: completed unless the task's
// Success Criteria are all ticked and an evidence section exists. It reads the
// body, which is where the boxes live.
func guardCompleteGate(w http.ResponseWriter, request map[string]any, doc document) bool {
	raw, present := request["status"]
	if !present {
		return true
	}
	value, _ := raw.(string)
	if value != string(domain.TaskStatusCompleted) {
		return true
	}
	body := taskBody(string(doc.raw))
	if replaced, ok := request["body"].(string); ok {
		body = replaced
	}
	if completeGateOpen(body) {
		writeRefusalError(w, rules.RefuseCompleteGate(), doc.item.Path)
		return false
	}
	return true
}

// completeGateOpen reports whether the complete gate refuses: an open box or a
// missing evidence section. It counts the Success Criteria boxes only, so a
// checkbox elsewhere in the body neither passes nor fails the gate.
func completeGateOpen(body string) bool {
	section := markdownSection(body, "# Success Criteria")
	for _, line := range strings.Split(section, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- [ ]") || strings.HasPrefix(trimmed, "- [/]") {
			return true
		}
	}
	return !strings.Contains(body, "# Results") && !strings.Contains(body, "# Pull Requests")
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
