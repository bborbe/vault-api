// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// treeEntry is one page file's identity on disk: its size and its modification
// time at nanosecond resolution.
type treeEntry struct {
	size    int64
	modTime int64
}

// treeState maps a page file's path to the identity it had when the state was
// captured. Two captures compare equal only when no page was written between
// them.
type treeState map[string]treeEntry

// captureTreeState records the identity of every markdown page under the given
// directories. It reads file metadata only — never a page body — so a build can
// afford to call it twice around its reads.
func captureTreeState(root string, dirs ...string) (treeState, error) {
	state := make(treeState)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		err := filepath.WalkDir(filepath.Join(root, dir), state.record)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	return state, nil
}

// record adds one walked entry to the state. A path that vanished under the walk
// is skipped rather than reported as a failure: the capture then differs from its
// successor, which is what makes the caller abandon rather than publish.
func (state treeState) record(path string, entry fs.DirEntry, err error) error {
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
		return nil
	}
	info, statErr := entry.Info()
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return nil
		}
		return statErr
	}
	state[path] = treeEntry{
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
	}
	return nil
}

// treeStateEqual reports whether two captures describe the same page set with
// the same identities. A file added, removed, resized or rewritten between the
// captures makes them unequal.
func treeStateEqual(a, b treeState) bool {
	if len(a) != len(b) {
		return false
	}
	for path, left := range a {
		right, ok := b[path]
		if !ok || left != right {
			return false
		}
	}
	return true
}
