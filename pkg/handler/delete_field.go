// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"net/http"
	"strings"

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
		document, ok := loadDocument(ctx, w, deps, mux.Vars(r)["id"], vaultParam(r))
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
			writeRefusalError(w, rules.RefuseSessionResetRequired(), document.item.Path)
			return
		}
		// Deleting an absent key is a no-op, not a write: the board's unflag
		// sends flag_set_by/flag_set_at after `flag` already cascaded them away,
		// and a second commit for a key that is not there would be noise.
		if !clearTouchesPage(key, document.frontmatter) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		clearKeyAndCompanions(document.clear, key)
		if !document.persist(ctx, w, deps) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// clearableField reports whether DELETE may remove this key. Seven keys are
// deletable: the two session fields the cleanup sweep clears, `running`, `flag`,
// and the three scheduling dates `planned_date`, `defer_date` and `due_date`.
//
// The scheduling dates are the row's calendar, not its lifecycle: they say when
// a row is wanted, never where it stands or who approved it, and a page without
// them is a valid page. The board removes them as part of ordinary writes —
// deferring a row past its planned_date drops the now-stale plan, and a
// recurring completion does the same against the next occurrence — so refusing
// the clear failed the whole defer or completion, not just the date.
//
// `running` is the board's liveness bit, not a transition: a row carries it
// while a session is expected on it, and the board that wrote it must be able to
// clear it when the row finishes or aborts. Without that clear a finished row
// keeps a stale `running: true` and is indistinguishable, from the vault file
// alone, from one that is genuinely live. It needs no ?reset=true marker — the
// marker protects a live session's identity, and `running` carries none.
//
// `flag` is the operator's picked marker and approval signal, and the board that
// sets it must be able to take it back: unflagging is how a row stops being
// picked, and without the clear the operator can set a flag from the board but
// never remove it. Clearing it removes its provenance in the same write (see
// clearKeyAndCompanions) — the three keys describe one act, and a reader
// that saw flag_set_by without a flag would attribute a writer to a flag that is
// no longer set.
//
// The provenance keys themselves are clearable only while no truthy flag remains
// on the page. Clearing them under a live flag would leave a flag no reader can
// attribute, which is exactly the bypass the provenance gate closes; the board's
// own unflag sends them after `flag`, so by then the flag is gone and the clear
// is the no-op it should be.
//
// Everything else stays refused. status, phase and task_identifier are the
// row's position in the lifecycle and are moved only by the typed routes that
// validate the transition (a bare clear would strand a row with no status).
// approved_by/approved_at are the approval record: approval is a verb, and a
// clear would erase who approved what. The TDR decision fields
// (decision_status, selected_option, reviewed, reviewed_date) are Boss-only and
// must not be cleared through this route. A further key is a decision for its
// own change, argued against this list — never a silent addition to the switch.
func clearableField(key string, frontmatter map[string]any) bool {
	switch key {
	case "claude_session_id", "claude_session_started", "running", "flag":
		return true
	case "planned_date", "defer_date", "due_date":
		return true
	case "flag_set_by", "flag_set_at":
		return !flagTruthy(frontmatter["flag"])
	}
	return false
}

// flagTruthy reports whether a page's `flag` value must be treated as set. The
// gate it feeds decides whether provenance may be cleared, so every branch fails
// closed: only an explicit false — a bool false, or a string that is neither
// "true" nor "yes" — reads as unset.
//
// A real YAML boolean is what vault-cli writes; older pages carry the string
// form. Any other shape (a number, a map, a list) is not a representation this
// gate understands, and a value it does not understand must not be read as
// "unflagged": the PATCH routes accept whatever JSON a caller sends, so treating
// an unrecognised value as false would let a caller clear the provenance under a
// flag another reader still honours — the unattributed-flag bypass this gate
// exists to close.
func flagTruthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "true", "yes":
			return true
		}
		return false
	default:
		return true
	}
}

// clearTouchesPage reports whether clearing key changes the page. A session reset
// also counts when only the host is left, so a stray host can always be removed.
func clearTouchesPage(key string, frontmatter map[string]any) bool {
	if _, present := frontmatter[key]; present {
		return true
	}
	_, hostPresent := frontmatter["claude_session_host"]
	return key == "claude_session_id" && hostPresent
}

// clearKeyAndCompanions removes key, with `flag` also its provenance, and with
// `claude_session_id` also the host that described that session.
// One clear is one act: vault-cli's ClearField("flag") already keeps this
// contract on disk, and the API is the single writer, so it must keep it too.
// clearFn is each document type's own removal verb (both record a frontmatter key
// removal the same way), passed in so the task and goal/topic handlers share one
// implementation without an interface of their own.
func clearKeyAndCompanions(clearFn func(key string), key string) {
	clearFn(key)
	if key == "flag" {
		clearFn("flag_set_by")
		clearFn("flag_set_at")
	}
	if key == "claude_session_id" {
		clearFn("claude_session_host")
	}
}
