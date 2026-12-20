// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"net/http"
	"sort"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// handleListObjectives serves GET /api/v1/objectives: every objective page in
// the configured objectives directory as a typed ObjectiveItem.
//
// Objectives are read on demand from the working tree rather than indexed: they
// are a small, rarely-edited set, and reading them here keeps the route additive
// without widening the index snapshot format.
func handleListObjectives(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if vault := vaultParam(r); vault != "" && !deps.isPrimaryVault(vault) {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error": "unknown_vault",
				"vault": vault,
			})
			return
		}
		if deps.objectivesDir == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		pages, err := deps.store.ListPages(r.Context(), deps.vaultPath, deps.objectivesDir)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error":  "read_failed",
				"reason": err.Error(),
			})
			return
		}
		items := make([]vaultapi.ObjectiveItem, 0, len(pages))
		for _, page := range pages {
			items = append(items, vaultapi.ObjectiveItemFromPage(page, deps.vaultPath, deps.vault))
		}
		sort.SliceStable(items, func(i, j int) bool { return items[i].ID < items[j].ID })
		writeJSON(w, http.StatusOK, vaultapi.ListResponse[vaultapi.ObjectiveItem]{
			Items: items,
			Total: len(items),
		})
	}
}
