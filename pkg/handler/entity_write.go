// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/gorilla/mux"

	"github.com/bborbe/vault-api/pkg/rules"
)

// entityKind names a goal or topic resource written by the goal/topic routes.
type entityKind string

const (
	kindGoal  entityKind = "goal"
	kindTopic entityKind = "topic"
)

// entityAllowedFields is the frontmatter a goal/topic PATCH may name. It mirrors
// the task allowlist minus the task-only keys, and deliberately excludes
// flag_set_by/flag_set_at: provenance is written by the same invocation that sets
// `flag`, never by a standalone field write.
//
// `running` is admitted because the board writes it on every start of either
// kind: vault-ui's RunGoal and RunTopic set the field after WorkOn.Execute has
// already flipped the row, so refusing it answered 400 for an operation whose
// write half had landed — the same failure the task allowlist closed in v0.71.1.
// It is listed here rather than unioned from lib.TaskPipelineFields(): this map
// mirrors the task allowlist minus the task-only keys, and the pipeline set
// carries keys (task_identifier, completed_date, trigger_count) a goal or topic
// page has no meaning for.
var entityAllowedFields = map[string]bool{
	"status": true, "phase": true, "assignee": true, "claude_session_id": true,
	"claude_session_started": true, "flag": true, "defer_date": true,
	"due_date": true, "target_date": true, "planned_date": true, "start_date": true,
	"priority": true, "category": true, "themes": true, "page_type": true,
	"stopped": true, "stop_date": true, "goals": true, "running": true,
}

// entityDocument is a goal or topic page loaded for writing.
type entityDocument struct {
	path        string
	raw         []byte
	frontmatter map[string]any
	changed     map[string]any
	// cleared names keys to remove from the block outright. It is separate from
	// changed because a removal is not a value: PatchFrontmatter renders a nil
	// value as `key: null`, which leaves the key present.
	cleared map[string]bool
}

// set records a frontmatter change; only changed keys are written back.
func (d *entityDocument) set(key string, value any) {
	d.frontmatter[key] = value
	d.changed[key] = value
	delete(d.cleared, key)
}

// clear records a frontmatter key removal. Reads see the key as absent
// immediately, and persist strips its lines from the file.
func (d *entityDocument) clear(key string) {
	delete(d.frontmatter, key)
	delete(d.changed, key)
	if d.cleared == nil {
		d.cleared = map[string]bool{}
	}
	d.cleared[key] = true
}

// loadEntityDocument resolves a goal/topic id to its page, reads it and parses
// its frontmatter. It writes the failure response and reports whether to go on.
//
// Goal and topic writes serve the primary vault only: the id resolves through the
// primary index and the page is read from the primary tree. A write that names
// another vault is refused rather than silently landing here — the caller asked
// for one vault, and answering with another vault's page (or 404ing because the
// primary happens to hold no such id) would be the wrong-vault write that task
// writes no longer make.
func loadEntityDocument(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	kind entityKind,
	id string,
	vault string,
) (entityDocument, bool) {
	if !deps.isPrimaryVault(vault) {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error":  "vault_write_unsupported",
			"reason": "goal and topic writes serve the primary vault only",
			"vault":  vault,
		})
		return entityDocument{}, false
	}
	var path, title, dir, invalid string
	found := false
	switch kind {
	case kindGoal:
		item, ok, inv := deps.index.GetGoal(id)
		found, path, title, dir, invalid = ok, item.Path, item.Title, deps.goalsDir, inv
	case kindTopic:
		item, ok := deps.index.GetTopic(id)
		found, path, title, dir = ok, item.Path, item.Title, deps.topicsDir
	}
	if !found {
		if invalid != "" {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error": "invalid_frontmatter", "reason": invalid, "path": id,
			})
			return entityDocument{}, false
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return entityDocument{}, false
	}
	page, err := deps.store.ReadPage(ctx, deps.vaultPath, dir, title)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "read_failed", "reason": err.Error(), "path": path,
		})
		return entityDocument{}, false
	}
	raw := []byte(string(page.Content))
	frontmatter, err := storage.ParseFrontmatterMap(ctx, raw)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error": "invalid_frontmatter", "reason": err.Error(), "path": path,
		})
		return entityDocument{}, false
	}
	return entityDocument{
		path:        path,
		raw:         raw,
		frontmatter: frontmatter,
		changed:     map[string]any{},
	}, true
}

// persist renders the changed keys into the original bytes and hands the file to
// git-rest. It answers its own failures.
func (d *entityDocument) persist(ctx context.Context, w http.ResponseWriter, deps writeDeps) bool {
	rendered, err := storage.PatchFrontmatter(ctx, d.changed, string(d.raw))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "render_failed", "reason": err.Error(), "path": d.path,
		})
		return false
	}
	if len(d.cleared) > 0 {
		renderedBytes, err := removeFrontmatterKeys(ctx, []byte(rendered), clearedKeys(d.cleared))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "render_failed", "reason": err.Error(), "path": d.path,
			})
			return false
		}
		rendered = string(renderedBytes)
	}
	if err := deps.writer.WriteFile(ctx, d.path, []byte(rendered)); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error": "git_rest_failed", "reason": err.Error(), "path": d.path,
		})
		return false
	}
	return true
}

// handlePatchEntity serves PATCH /api/v1/{goals,topics}/{id}: a typed partial
// frontmatter write with the goal/topic allowlist, enum validation and guards.
func handlePatchEntity(deps writeDeps, kind entityKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request map[string]any
		if !decodeBodyLimited(w, r, &request, maxWriteBodyBytes) {
			return
		}
		document, ok := loadEntityDocument(ctx, w, deps, kind, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		if !entityFieldRefusal(w, request, document.path) {
			return
		}
		if !entityEnumValidation(ctx, w, request, document.path) {
			return
		}
		if !applyEntityGuards(w, request, document, deps.clock.Now().Time()) {
			return
		}
		for key, value := range request {
			document.set(key, value)
		}
		if !document.persist(ctx, w, deps) {
			return
		}
		writeJSON(w, http.StatusOK, document.frontmatter)
	}
}

// entityFieldRefusal refuses a key outside the goal/topic allowlist, and answers
// the approval record with the actionable approval-is-a-verb code (not a bare
// unknown_field), matching the task PATCH path.
func entityFieldRefusal(w http.ResponseWriter, request map[string]any, path string) bool {
	for key := range request {
		if key == "approved_by" || key == "approved_at" {
			writeRefusalError(w, rules.RefuseApprovalRecordWrite(), path)
			return false
		}
		if !entityAllowedFields[key] {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "unknown_field", "field": key, "path": path,
			})
			return false
		}
	}
	return true
}

// entityEnumValidation refuses a status or phase outside the enum, so a bogus
// value cannot write a page the index then excludes (a goal with an unknown
// status vanishes from every list and cannot be cleared).
func entityEnumValidation(
	ctx context.Context,
	w http.ResponseWriter,
	request map[string]any,
	path string,
) bool {
	if raw, present := request["status"]; present {
		if !validateEntityStatus(ctx, w, raw, request, path) {
			return false
		}
	}
	if raw, present := request["phase"]; present {
		if !validateEntityPhase(w, raw, request, path) {
			return false
		}
	}
	return true
}

// validateEntityStatus validates and canonicalizes a request status, answering a
// refusal itself and reporting whether to continue.
func validateEntityStatus(
	ctx context.Context,
	w http.ResponseWriter,
	raw any,
	request map[string]any,
	path string,
) bool {
	rawValue := fmt.Sprint(raw)
	if rawValue == "" {
		return true
	}
	if err := domain.GoalStatus(rawValue).Validate(ctx); err != nil {
		writeRefusalError(w, rules.UnknownStatus(rawValue), path)
		return false
	}
	value := canonicalGoalStatus(rawValue)
	if canonical, ok := domain.NormalizeTaskStatus(value); ok {
		value = string(canonical)
	}
	request["status"] = value
	return true
}

// validateEntityPhase validates and canonicalizes a request phase.
func validateEntityPhase(w http.ResponseWriter, raw any, request map[string]any, path string) bool {
	value := fmt.Sprint(raw)
	if value == "" {
		return true
	}
	target, ok := domain.NormalizeTaskPhase(value)
	if !ok {
		writeRefusalError(w, rules.UnknownPhase(value), path)
		return false
	}
	request["phase"] = string(target)
	return true
}

// canonicalGoalStatus maps the legacy goal-status aliases onto the canonical
// spelling the guards and the board expect, so a guard comparing "hold" also
// catches the "on_hold" alias (which GoalStatus accepts but NormalizeTaskStatus
// does not map).
func canonicalGoalStatus(value string) string {
	switch value {
	case "on_hold":
		return "hold"
	case "active":
		return "in_progress"
	}
	return value
}

// handleApproveEntity serves POST /api/v1/{goals,topics}/{id}/approve: it records
// the approval and moves the page into planning, through the same guards the task
// approve endpoint uses (blank approver, non-todo phase, existing record).
func handleApproveEntity(deps writeDeps, kind entityKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request approveRequest
		if !decodeBody(w, r, &request) {
			return
		}
		document, ok := loadEntityDocument(ctx, w, deps, kind, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		now := deps.clock.Now().Time()
		phase := domain.TaskPhase("")
		if raw, ok := document.frontmatter["phase"].(string); ok {
			if normalized, ok := domain.NormalizeTaskPhase(raw); ok {
				phase = normalized
			}
		}
		hasRecord := document.frontmatter["approved_by"] != nil ||
			document.frontmatter["approved_at"] != nil
		if err := rules.ValidateApprove(request.ApprovedBy, phase, hasRecord, now); err != nil {
			writeRefusalError(w, err, document.path)
			return
		}
		document.set("approved_by", request.ApprovedBy)
		document.set("approved_at", now)
		document.set("phase", "planning")
		if !document.persist(ctx, w, deps) {
			return
		}
		writeJSON(w, http.StatusOK, document.frontmatter)
	}
}

// handleDeleteEntityField serves DELETE /api/v1/{goals,topics}/{id}/fields/{key}.
func handleDeleteEntityField(deps writeDeps, kind entityKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		key := mux.Vars(r)["key"]
		document, ok := loadEntityDocument(ctx, w, deps, kind, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		if !clearableField(key, document.frontmatter) {
			writeJSON(
				w,
				http.StatusBadRequest,
				map[string]string{"error": "field_not_clearable", "field": key},
			)
			return
		}
		if key == "claude_session_id" && r.URL.Query().Get("reset") != "true" {
			writeRefusalError(w, rules.RefuseSessionResetRequired(), document.path)
			return
		}
		if _, present := document.frontmatter[key]; !present {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		clearKeyAndFlagProvenance(document.clear, key)
		if !document.persist(ctx, w, deps) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// applyEntityGuards runs the goal/topic guard set: session immutability, the
// defer rule (including hold+defer resolved across request and file), and flag
// provenance. It mirrors the task guards minus the task-only complete gate.
func applyEntityGuards(
	w http.ResponseWriter,
	request map[string]any,
	doc entityDocument,
	now time.Time,
) bool {
	if raw, present := request["claude_session_id"]; present {
		current, _ := doc.frontmatter["claude_session_id"].(string)
		next, _ := raw.(string)
		if uuidPattern.MatchString(current) && next != current {
			writeRefusalError(w, rules.RefuseSessionOverwrite(current, next), doc.path)
			return false
		}
	}
	if _, present := request["flag"]; present {
		doc.set("flag_set_by", "operator")
		doc.set("flag_set_at", now)
	}
	// Resolve the effective defer_date and status from the request or the file,
	// so hold+defer is refused whichever side carries each key. A pre-existing
	// hold+defer page is not re-refused on an unrelated PATCH.
	return resolveDeferHold(w, request, doc.frontmatter, doc.path, now)
}
