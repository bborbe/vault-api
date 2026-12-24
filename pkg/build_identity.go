// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"runtime/debug"

	"github.com/bborbe/vault-api/pkg/version"
)

// BuildIdentity names the exact code this binary was built from. It is stamped on
// the persisted index: rows written by any other build are served only until a
// full rebuild has replaced them, because the code that computed them may differ.
// Whether they can be decoded at all is SnapshotLayout's question.
//
// A release tag is the identity on its own: it names a distinct build, and the
// commit is appended only when the tree is clean. A goreleaser build reports
// vcs.modified=true (its checkout is dirty during the build), so the dirty flag
// must not disqualify a release tag.
//
// Every untagged build reports version.Version "dev", so a dev build needs a
// clean VCS stamp: the commit Go stamps into the binary is its identity. A dev
// build from a modified tree, or with no VCS stamp, has no stable identity (two
// dirty builds of one commit can differ) and returns "", which disables
// persistence rather than risk a wrong decode.
func BuildIdentity() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	return buildIdentityFrom(version.Version, info.Settings)
}

func buildIdentityFrom(tag string, settings []debug.BuildSetting) string {
	revision := ""
	modified := false
	for _, setting := range settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	// A release tag is a distinct build on its own. A goreleaser build reports
	// vcs.modified=true (its checkout is not clean), so the dirty flag must not
	// disqualify a release: only a dev build needs a clean VCS stamp.
	if tag != "" && tag != "dev" {
		if revision != "" && !modified {
			return tag + "+" + revision
		}
		return tag
	}
	if revision == "" || modified {
		return ""
	}
	return tag + "+" + revision
}
