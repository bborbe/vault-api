// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"net/http"
	"strings"

	"github.com/gorilla/mux"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// handleGetDecision serves GET /api/v1/decisions/{name}: one `40 Decisions`
// record page as a typed DecisionItem.
//
// The route addresses the record by its filename stem, never by a vault path.
// The body is the page text after the closing frontmatter fence, including the
// newline that ends the fence line, because the consumer hashes that exact
// text and a trimmed body would hash differently.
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
		writeJSON(w, http.StatusOK, vaultapi.DecisionItem{
			Name:          name,
			RelatedTask:   page.GetString("related_task"),
			AckedRevision: page.GetString("acked_revision"),
			Body:          decisionBody(string(page.Content)),
		})
	}
}

// decisionBody returns the page text after the closing frontmatter fence,
// including the newline that ends the closing fence line — the text the
// consumer's body hash covers.
//
// The fence is matched per line, never by substring search: a frontmatter value
// containing `---` (a quoted command, a YAML block scalar) or a page whose first
// line is `----` must not split the page at the wrong place. A page that does
// not open with a `---` fence line, or carries no closing fence line, has no
// frontmatter and the whole text is the body.
func decisionBody(text string) string {
	lines := strings.SplitAfter(text, "\n")
	if len(lines) == 0 || fenceLine([]byte(lines[0])) != "---" {
		return text
	}
	for i := 1; i < len(lines); i++ {
		if fenceLine([]byte(lines[i])) != "---" {
			continue
		}
		var body strings.Builder
		body.WriteString(lines[i][len("---"):])
		for _, rest := range lines[i+1:] {
			body.WriteString(rest)
		}
		return body.String()
	}
	return text
}
