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
// field-clear cannot silently drop a live session; every other key clears without
// the marker.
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
		document.set(key, nil)
		if !document.persist(ctx, w, deps) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// clearableField reports whether DELETE may remove this key. Only the session
// fields the cleanup sweep clears are deletable; status, phase, task_identifier,
// the approval record and TDR decision fields are refused.
func clearableField(key string) bool {
	switch key {
	case "claude_session_id", "claude_session_started":
		return true
	}
	return false
}
