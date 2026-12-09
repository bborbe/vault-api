// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import "net/http"

// handleFolders serves GET /api/v1/folders: one vault's hierarchy directories,
// ordered by category then numeric prefix.
//
// The vault is a query parameter defaulting to the instance's primary vault,
// exactly as the page routes take it, so a single-vault deployment needs no
// parameter and a multi-vault one can name any vault it serves. A consumer that
// needs "the Goals folder" reads `goals[0]` instead of listing the vault root
// itself — which is what this endpoint exists to retire.
func handleFolders(deps PageDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		index, ok := pageIndex(w, r, deps)
		if !ok {
			return
		}
		folders, err := index.Folders()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		writeJSON(w, http.StatusOK, folders)
	}
}
