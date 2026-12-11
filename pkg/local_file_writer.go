// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/bborbe/errors"
)

// ErrWritePathInvalid is returned for a write path the local writer refuses to
// touch: empty, absolute, or resolving outside the vault.
var ErrWritePathInvalid = stderrors.New("invalid write path")

// defaultFileMode is the mode a newly created page gets. An existing page keeps
// its own mode.
const defaultFileMode os.FileMode = 0o644

// NewLocalFileWriter returns a FileWriter that writes vault-relative paths
// straight into the working tree at vaultPath.
//
// It is the local-mode writer. On a laptop the vault is a checkout that
// git-ai-sync commits and pushes on its own schedule, so routing a board write
// through a remote git-rest would send it out to the cluster and back through
// GitHub before it reached the file the operator is looking at — and would make
// every local write depend on a remote credential. Committing stays git-ai-sync's
// job; this writer only lands the bytes.
//
// The write is atomic: the content goes to a temporary file in the target's own
// directory and is renamed over the target, so a reader (the index refresh, an
// editor, git-ai-sync) sees either the old file or the new one, never a torn one.
// The temporary name carries no .md suffix, so nothing that scans pages picks it
// up.
func NewLocalFileWriter(vaultPath string) FileWriter {
	return &localFileWriter{root: filepath.Clean(vaultPath)}
}

type localFileWriter struct {
	root string
}

// WriteFile replaces the vault-relative filePath with content.
func (w *localFileWriter) WriteFile(ctx context.Context, filePath string, content []byte) error {
	target, err := w.resolve(ctx, filePath)
	if err != nil {
		return errors.Wrapf(ctx, err, "resolve write path %q", filePath)
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return errors.Wrapf(ctx, err, "create directory for %q", filePath)
	}
	mode := defaultFileMode
	if info, statErr := os.Stat(target); statErr == nil {
		mode = info.Mode().Perm()
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return errors.Wrapf(ctx, err, "create temporary file for %q", filePath)
	}
	tmpName := tmp.Name()
	// Removing the temporary file is a no-op once the rename has moved it.
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return errors.Wrapf(ctx, err, "write temporary file for %q", filePath)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return errors.Wrapf(ctx, err, "sync temporary file for %q", filePath)
	}
	if err := tmp.Close(); err != nil {
		return errors.Wrapf(ctx, err, "close temporary file for %q", filePath)
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return errors.Wrapf(ctx, err, "set mode on temporary file for %q", filePath)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return errors.Wrapf(ctx, err, "rename temporary file over %q", filePath)
	}
	return nil
}

// resolve maps a vault-relative, slash-separated path to a file under the root,
// refusing anything that is empty, absolute or climbs out of the vault. The
// handlers only ever pass paths taken from the index, but the writer is the last
// place the path is checked before it touches the disk, so it does not trust them.
func (w *localFileWriter) resolve(ctx context.Context, filePath string) (string, error) {
	if filePath == "" {
		return "", errors.Wrap(ctx, ErrWritePathInvalid, "path is empty")
	}
	if path.IsAbs(filePath) || filepath.IsAbs(filePath) {
		return "", errors.Wrap(ctx, ErrWritePathInvalid, "path is absolute")
	}
	cleaned := path.Clean(filePath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.Wrap(ctx, ErrWritePathInvalid, "path escapes the vault")
	}
	target := filepath.Join(w.root, filepath.FromSlash(cleaned))
	rel, err := filepath.Rel(w.root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.Wrap(ctx, ErrWritePathInvalid, "path escapes the vault")
	}
	return target, nil
}
