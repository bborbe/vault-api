// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bborbe/errors"

	"github.com/bborbe/vault-api/pkg/gitrest"
)

// ErrWritePathInvalid is returned for a write path the local writer refuses to
// touch: empty, absolute, or resolving outside the vault.
var ErrWritePathInvalid = stderrors.New("invalid write path")

// defaultFileMode is the mode a newly created page gets. An existing page keeps
// its own mode.
const defaultFileMode os.FileMode = 0o644

// NewLocalFileWriter returns a FileClient that writes, deletes and lists
// vault-relative paths straight in the working tree at vaultPath.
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
func NewLocalFileWriter(vaultPath string) FileClient {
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

// DeleteFile removes the vault-relative file at filePath. A missing file answers
// a wrapped *gitrest.StatusError with status 404, matching git-rest's delete
// route, so a caller treating "already gone" as success handles both writers the
// same way.
func (w *localFileWriter) DeleteFile(ctx context.Context, filePath string) error {
	target, err := w.resolve(ctx, filePath)
	if err != nil {
		return errors.Wrapf(ctx, err, "resolve delete path %q", filePath)
	}
	if err := os.Remove(target); err != nil {
		if os.IsNotExist(err) {
			return errors.Wrapf(ctx, &gitrest.StatusError{
				StatusCode: http.StatusNotFound,
				Body:       err.Error(),
			}, "delete %q", filePath)
		}
		return errors.Wrapf(ctx, &gitrest.StatusError{
			StatusCode: http.StatusInternalServerError,
			Body:       err.Error(),
		}, "delete %q", filePath)
	}
	return nil
}

// ListFiles returns the vault-relative paths matching glob, using filepath.Match
// against the full path so `*` does not cross `/` — the same semantics git-rest
// applies to its list route.
func (w *localFileWriter) ListFiles(ctx context.Context, glob string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(w.root, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(w.root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		matched, err := filepath.Match(glob, rel)
		if err != nil {
			return err
		}
		if matched {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "list files for glob %q", glob)
	}
	sort.Strings(files)
	return files, nil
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
