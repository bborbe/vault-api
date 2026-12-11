// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"net/http"

	"github.com/gorilla/mux"

	"github.com/bborbe/vault-api/pkg/rules"
)

// handleDeleteField serves DELETE /api/v1/tasks/{id}/fields/{key}: it removes one
// frontmatter key. A clear of claude_session_id must carry ?reset=true, so a bare
// field-clear cannot silently drop a live session; every other clearable key
// clears without the marker.
func handleDeleteField(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		key := mux.Vars(r)["key"]
		if key == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_field"})
			return
		}
		document, ok := loadDocument(ctx, w, deps, mux.Vars(r)["id"])
		if !ok {
			return
		}
		if !clearableField(key) {
			writeJSON(
				w,
				http.StatusBadRequest,
				map[string]string{"error": "field_not_clearable", "field": key},
			)
			return
		}
		if key == "claude_session_id" && r.URL.Query().Get("reset") != "true" {
			writeRefusalError(w, rules.RefuseSessionResetRequired(), document.item.Path)
			return
		}
		document.clear(key)
		if !document.persist(ctx, w, deps) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// clearableField reports whether DELETE may remove this key. Three keys are
// deletable: the two session fields the cleanup sweep clears, and `running`.
//
// `running` is the board's liveness bit, not a transition: a row carries it
// while a session is expected on it, and the board that wrote it must be able to
// clear it when the row finishes or aborts. Without that clear a finished row
// keeps a stale `running: true` and is indistinguishable, from the vault file
// alone, from one that is genuinely live. It needs no ?reset=true marker — the
// marker protects a live session's identity, and `running` carries none.
//
// Everything else stays refused. status, phase and task_identifier are the
// row's position in the lifecycle and are moved only by the typed routes that
// validate the transition (a bare clear would strand a row with no status).
// approved_by/approved_at are the approval record: approval is a verb, and a
// clear would erase who approved what. The TDR decision fields
// (decision_status, selected_option, reviewed, reviewed_date) are Boss-only and
// must not be cleared through this route. A further key is a decision for its
// own change, argued against this list — never a silent addition to the switch.
func clearableField(key string) bool {
	switch key {
	case "claude_session_id", "claude_session_started", "running":
		return true
	}
	return false
}
