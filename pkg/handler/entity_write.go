// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/bborbe/vault/pkg/domain"
	"github.com/bborbe/vault/pkg/storage"
	"github.com/gorilla/mux"

	"github.com/bborbe/vault-api/pkg/gitrest"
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
// It is listed here rather than unioned from lib.TaskPipelineFields(): that set
// carries keys (current_job, completed_date, trigger_count) a goal or topic page
// has no meaning for.
var entityAllowedFields = map[string]bool{
	"status": true, "phase": true, "assignee": true, "claude_session_id": true,
	"claude_session_host":    true,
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
	// vault and writer record where the page lives, so a write to an attached
	// vault lands in that vault's own tree through its own writer (and its
	// indexing wrapper announces the change under that vault's name).
	vault  string
	writer gitrest.Client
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
// vault names the vault the caller is writing to: empty means the primary vault,
// the only one this instance wrote to before multi-vault writes existed. A named
// vault is resolved inside that vault alone, never by falling back to the
// primary: an id the named vault does not hold is a 404 even when the primary
// holds the same id, because a write must not land in a vault the caller did not
// name.
func loadEntityDocument(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	kind entityKind,
	id string,
	vault string,
) (entityDocument, bool) {
	var (
		path, title, dir, invalid string
		vaultPath, vaultName      string
		writer                    gitrest.Client
		found                     bool
	)
	if deps.isPrimaryVault(vault) {
		vaultPath, vaultName, writer = deps.vaultPath, deps.vault, deps.writer
		switch kind {
		case kindGoal:
			item, ok, inv := deps.index.GetGoal(id)
			found, path, title, dir, invalid = ok, item.Path, item.Title, deps.goalsDir, inv
		case kindTopic:
			item, ok := deps.index.GetTopic(id)
			found, path, title, dir = ok, item.Path, item.Title, deps.topicsDir
		}
	} else {
		if !deps.index.HasVault(vault) {
			writeUnknownVault(w, vault)
			return entityDocument{}, false
		}
		switch kind {
		case kindGoal:
			item, cfg, inv, ok := deps.index.GetGoalInVault(vault, id)
			found, path, title, dir, invalid = ok, item.Path, item.Title, cfg.GoalsDir, inv
			vaultPath, vaultName = cfg.VaultPath, cfg.VaultName
		case kindTopic:
			item, cfg, ok := deps.index.GetTopicInVault(vault, id)
			found, path, title, dir = ok, item.Path, item.Title, cfg.TopicsDir
			vaultPath, vaultName = cfg.VaultPath, cfg.VaultName
		}
	}
	if !found {
		writeMissingPage(w, invalid, id)
		return entityDocument{}, false
	}
	if writer == nil {
		var ok bool
		writer, ok = deps.writerFor(vault)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":  "vault_write_unavailable",
				"reason": "this instance has no writer for the named vault",
				"vault":  vault,
				"path":   path,
			})
			return entityDocument{}, false
		}
	}
	page, err := deps.store.ReadPage(ctx, vaultPath, dir, title)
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
		vault:       vaultName,
		writer:      writer,
	}, true
}

// persist renders the changed keys into the original bytes and hands the file to
// git-rest through the writer of the vault the document was loaded from, so a
// page held by an attached vault is committed to that vault's tree and its
// indexing wrapper announces the change under that vault's name. It answers its
// own failures.
func (d *entityDocument) persist(ctx context.Context, w http.ResponseWriter) bool {
	if d.writer == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "vault_write_unavailable",
			"reason": "this document was loaded for reading and has no writer",
			"vault":  d.vault,
			"path":   d.path,
		})
		return false
	}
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
	if err := d.writer.WriteFile(ctx, d.path, []byte(rendered)); err != nil {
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
		if !applyEntityGuards(w, request, &document, deps.clock.Now().Time()) {
			return
		}
		for key, value := range request {
			document.set(key, value)
		}
		if !document.persist(ctx, w) {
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
		if !document.persist(ctx, w) {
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
		clearKeyAndCompanions(document.clear, key)
		if !document.persist(ctx, w) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// applyEntityGuards runs the goal/topic guard set: session immutability, the
// defer rule (including hold+defer resolved across request and file), and the
// flag rule. It mirrors the task guards minus the task-only complete gate.
func applyEntityGuards(
	w http.ResponseWriter,
	request map[string]any,
	doc *entityDocument,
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
	// Validate a defer_date supplied by the request. A hold status alongside a
	// defer_date is allowed (hold means paused; defer_date is a hide-until gate).
	if !resolveDeferHold(w, request, doc.path, now) {
		return false
	}
	applySessionHostRule(request, doc.frontmatter["claude_session_id"], doc.clear)
	applyFlagRule(request, doc.frontmatter["status"], doc.clear, now)
	return true
}
