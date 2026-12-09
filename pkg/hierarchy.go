// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Suffixes are the recognized hierarchy folder suffixes, in category order.
// The order is the sort's primary key: every Themes folder sorts before every
// Objectives folder, and so on.
var Suffixes = []string{"Themes", "Objectives", "Goals", "Tasks"}

// missingPrefix is the sort weight for a folder whose name carries no numeric
// prefix, so such a folder orders last within its category.
const missingPrefix = 9999

// HierarchyFolders is one vault's discovered hierarchy directories, ordered by
// category then numeric prefix. Names are vault-relative, so a consumer needs
// no path of its own to render or link them.
//
// The per-category slices partition the same names: a caller that wants "the
// Goals folder" reads Goals, and a caller that renders the whole hierarchy
// reads Folders.
type HierarchyFolders struct {
	Vault      string   `json:"vault"`
	Folders    []string `json:"folders"`
	Themes     []string `json:"themes"`
	Objectives []string `json:"objectives"`
	Goals      []string `json:"goals"`
	Tasks      []string `json:"tasks"`
}

// Folders returns the hierarchy directories of the vault this index serves.
//
// It reads the vault root on every call rather than caching: a hierarchy folder
// is renamed roughly never, the read is one directory listing, and a cache
// would need its own invalidation against the refresh the page index already
// runs. This is the one directory read vault-api performs outside its page
// index, and it lives here so no consumer has to read the vault itself.
func (i *LinkIndex) Folders() (HierarchyFolders, error) {
	folders := DiscoverHierarchyFolders(i.cfg.VaultPath)
	return HierarchyFolders{
		Vault:      i.cfg.VaultName,
		Folders:    folders,
		Themes:     byCategory(folders, "Themes"),
		Objectives: byCategory(folders, "Objectives"),
		Goals:      byCategory(folders, "Goals"),
		Tasks:      byCategory(folders, "Tasks"),
	}, nil
}

// DiscoverHierarchyFolders returns the top-level directories under vaultPath
// whose name ends with one of Suffixes, ordered by category, then numeric
// prefix, then case-insensitively by name.
//
// A missing or unreadable vault path yields an empty slice rather than an
// error: the consumer this replaces gated on the path existing, which swallowed
// the stat error and reported the path as absent. Returning an error here would
// turn "the vault is not mounted yet" into a failed board render.
func DiscoverHierarchyFolders(vaultPath string) []string {
	if vaultPath == "" {
		return []string{}
	}
	entries, err := os.ReadDir(vaultPath)
	if err != nil {
		return []string{}
	}

	folders := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !isDir(filepath.Join(vaultPath, entry.Name())) {
			continue
		}
		if suffixFor(entry.Name()) == "" {
			continue
		}
		folders = append(folders, entry.Name())
	}

	sort.SliceStable(folders, func(i, j int) bool {
		left := sortKey(folders[i])
		right := sortKey(folders[j])
		if left.category != right.category {
			return left.category < right.category
		}
		if left.prefix != right.prefix {
			return left.prefix < right.prefix
		}
		return left.name < right.name
	})

	return folders
}

// byCategory keeps the names whose suffix is the given category, preserving the
// order DiscoverHierarchyFolders produced.
func byCategory(folders []string, suffix string) []string {
	out := make([]string, 0, len(folders))
	for _, folder := range folders {
		if suffixFor(folder) == suffix {
			out = append(out, folder)
		}
	}
	return out
}

// isDir reports whether path is a directory, following symlinks so a symlinked
// hierarchy folder is discovered the same way a real one is.
func isDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.IsDir()
}

// key is a folder's computed sort tuple.
type key struct {
	category int
	prefix   int
	name     string
}

// sortKey computes the sort tuple for a folder name: the category index, the
// numeric prefix, and the lower-cased name.
func sortKey(name string) key {
	suffix := suffixFor(name)
	return key{
		category: categoryFor(suffix),
		prefix:   folderPrefix(name, suffix),
		name:     strings.ToLower(name),
	}
}

// folderPrefix reads the numeric prefix a folder name carries before its
// category suffix — "24 Goals" is 24 — or missingPrefix when it carries none.
func folderPrefix(name, suffix string) int {
	if suffix == "" {
		return missingPrefix
	}
	fields := strings.Fields(strings.TrimSpace(strings.TrimSuffix(name, suffix)))
	if len(fields) == 0 {
		return missingPrefix
	}
	parsed, err := strconv.Atoi(fields[0])
	if err != nil {
		return missingPrefix
	}
	return parsed
}

// suffixFor returns the first Suffixes entry the name ends with, or "" when none
// matches.
func suffixFor(name string) string {
	for _, suffix := range Suffixes {
		if strings.HasSuffix(name, suffix) {
			return suffix
		}
	}
	return ""
}

// categoryFor returns the Suffixes position of a suffix, or the missing weight
// when the suffix is unknown.
func categoryFor(suffix string) int {
	for idx, candidate := range Suffixes {
		if candidate == suffix {
			return idx
		}
	}
	return missingPrefix
}
