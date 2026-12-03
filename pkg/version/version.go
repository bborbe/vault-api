// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package version

// Version is the vault-api build version, overridden at link time via
// -ldflags "-X github.com/bborbe/vault-api/pkg/version.Version=<tag>".
var Version = "dev"
