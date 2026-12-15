// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/gorilla/mux"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// handleGetDecision serves GET /api/v1/decisions/{name}: one `40 Decisions`
// record page as a typed DecisionItem.
//
// The route addresses the record by its filename stem, never by a vault path.
// The body is returned byte-identical to the consumer's SplitFrontmatter body —
// the newline immediately after the closing `---` is part of it, because the
// consumer hashes that exact text and a trimmed body would hash differently.
func handleGetDecision(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if vault := vaultParam(r); vault != "" && !deps.isPrimaryVault(vault) {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error": "unknown_vault",
				"vault": vault,
			})
			return
		}
		if deps.decisionsDir == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		name := strings.TrimSpace(mux.Vars(r)["name"])
		if name == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		page, err := deps.store.ReadPage(r.Context(), deps.vaultPath, deps.decisionsDir, name)
		if err != nil {
			if vaultapi.IsNotFound(err) {
				writeJSON(w, http.StatusNotFound, map[string]string{
					"error": "not_found",
					"path":  name,
				})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error":  "read_failed",
				"reason": err.Error(),
				"path":   name,
			})
			return
		}
		raw := []byte(string(page.Content))
		frontmatter, parseErr := storage.ParseFrontmatterMap(r.Context(), raw)
		if parseErr != nil {
			// A malformed frontmatter header is not an error for this route, matching
			// the consumer's SplitFrontmatter: the fields read empty and the body is
			// whatever the split rule returns.
			frontmatter = nil
		}
		writeJSON(w, http.StatusOK, vaultapi.DecisionItem{
			Name:          name,
			RelatedTask:   frontmatterString(frontmatter, "related_task"),
			AckedRevision: frontmatterString(frontmatter, "acked_revision"),
			Body:          decisionBody(string(raw)),
		})
	}
}

// frontmatterString reads one frontmatter value as a string, empty when the key
// is absent or null.
func frontmatterString(frontmatter map[string]any, key string) string {
	value, ok := frontmatter[key]
	if !ok || value == nil {
		return ""
	}
	if s, ok := value.(string); ok {
		return s
	}
	return fmt.Sprint(value)
}

// decisionBody returns the page text after the closing frontmatter fence, using
// the consumer's own SplitFrontmatter rule: a page that does not start with
// `---`, or carries no closing fence, has no frontmatter and the whole text is
// the body. The returned text includes the newline immediately after the closing
// `---`, which the consumer's body hash covers.
func decisionBody(text string) string {
	if !strings.HasPrefix(text, "---") {
		return text
	}
	parts := strings.SplitN(text, "---", 3)
	if len(parts) < 3 {
		return text
	}
	return parts[2]
}
