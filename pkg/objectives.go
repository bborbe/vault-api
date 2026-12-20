// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"path/filepath"

	"github.com/bborbe/vault-cli/pkg/domain"
)

// ObjectiveItemFromPage projects one objective page into the typed ObjectiveItem
// served by GET /api/v1/objectives. vaultPath is the vault root the page belongs
// to and vaultName the vault's registered name.
func ObjectiveItemFromPage(page *domain.Page, vaultPath, vaultName string) ObjectiveItem {
	rel, err := filepath.Rel(vaultPath, page.FilePath)
	if err != nil {
		rel = page.FilePath
	}
	return ObjectiveItem{
		ID:          slugify(page.Name),
		Title:       page.Name,
		Path:        filepath.ToSlash(rel),
		Status:      page.GetString("status"),
		Phase:       page.GetString("phase"),
		PhaseSet:    page.Get("phase") != nil,
		StatedShare: page.GetString("stated_share"),
		Flag:        page.Flag(),
		FlagYAML:    flagYAML(page),
		FlagSetBy:   page.GetString("flag_set_by"),
		Vault:       vaultName,
	}
}
