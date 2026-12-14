// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"runtime/debug"

	"github.com/bborbe/vault-api/pkg/version"
)

// BuildIdentity names the exact code this binary was built from. It keys the
// persisted index: a snapshot written by any other build is discarded, because
// the row types it encodes may have changed shape.
//
// The release tag alone is not enough — every untagged build reports
// version.Version "dev" — so the commit Go stamps into the binary is the core of
// the identity. A build from a modified tree has no stable identity (two dirty
// builds of one commit can differ) and returns "", which disables persistence
// rather than risk a wrong decode.
//
// A goreleaser build carries no VCS stamp at all (it builds outside the git
// checkout), so a binary without vcs.revision falls back to the link-time tag:
// a release tag is a distinct build, while "dev" is not, so a dev build with no
// VCS stamp still has no identity.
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
