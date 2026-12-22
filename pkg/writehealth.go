// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

// WriteHealth reports whether the write path through git-rest is currently
// stalled. It is the readiness signal the index and tree freshness checks
// cannot provide: a saturated git-rest leaves both fresh while every claim and
// write blocks. Stalled returns a human-readable reason naming the stalled
// operation and its duration.
type WriteHealth interface {
	Stalled() (bool, string)
}
