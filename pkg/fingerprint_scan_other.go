// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !darwin

package vaultapi

import (
	"context"
	stderrors "errors"
)

// bulkScanFingerprintDir reports that no bulk directory scan exists on this
// platform; scanFingerprintDir then falls back to the per-entry stat path.
func bulkScanFingerprintDir(_ context.Context, _ string) ([]fingerprintEntry, error) {
	return nil, stderrors.New("bulk directory scan unsupported")
}

// bulkScanFingerprintDirUnsorted reports that no bulk directory scan exists on
// this platform; scanPageDirEntriesUnsorted falls back to the per-entry path.
func bulkScanFingerprintDirUnsorted(_ context.Context, _ string) ([]fingerprintEntry, error) {
	return nil, stderrors.New("bulk directory scan unsupported")
}
