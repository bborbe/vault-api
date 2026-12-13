// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"net/http"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// handleListVaults serves every vault vault-cli's config declares, so a daemon
// can read its vault list over HTTP instead of shelling `vault-cli config
// list`. The list is projected once at startup from the config loader — this
// handler neither reads the config nor starts a process.
//
// A build that never loaded the list answers 503 rather than an empty list: an
// empty answer would read as "no vault is configured", which is the opposite of
// the truth and would silently skip every vault a consumer was meant to serve.
func handleListVaults(index *vaultapi.Index) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		vaults, configured := index.ConfiguredVaults()
		if !configured {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":  "vault_list_unavailable",
				"reason": "the vault list was not loaded at startup",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items": vaults,
			"total": len(vaults),
		})
	}
}
