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
// builds of one commit can differ), and neither does a build with no VCS stamp;
// both return "", which disables persistence rather than risk a wrong decode.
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
	if revision == "" || modified {
		return ""
	}
	return tag + "+" + revision
}
