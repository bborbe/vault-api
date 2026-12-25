// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"path"
	"path/filepath"
	"strings"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"

	"github.com/bborbe/vault-api/pkg/gitrest"
)

// FileClient is the file surface the indexing decorator wraps: write, delete and
// list vault-relative files. It is wider than FileWriter so the decorator can
// satisfy gitrest.Client while the pull resolver still depends on WriteFile only.
//
//counterfeiter:generate -o ../mocks/file-client.go --fake-name FileClient . FileClient
type FileClient interface {
	// WriteFile replaces path with content.
	WriteFile(ctx context.Context, path string, content []byte) error
	// DeleteFile removes the vault-relative file at path.
	DeleteFile(ctx context.Context, path string) error
	// ListFiles returns the vault-relative paths matching glob.
	ListFiles(ctx context.Context, glob string) ([]string, error)
}

// NewIndexingWriter wraps a writer so every file it lands is also applied to the
// index in the same call.
//
// The defect this closes is an asymmetry, not a bug in any one handler: the
// create and reopen paths called UpsertTask after writing, and every other write
// path — PATCH status, PATCH phase, approve, DELETE field, the goal/topic PATCH,
// the content PUT, the answer write and the pull resolver — did not. Measured
// 2026-12-10: a frontmatter PATCH reached the file in 0.05 s and the API served
// the old row for over 180 s, because the index is rebuilt only when the working
// tree's HEAD moves and at most once per ten minutes.
//
// It is a decorator rather than a call added to each handler on purpose. The
// defect IS a forgotten call site, and a wrapper makes forgetting impossible:
// anything wired through this writer indexes what it writes. A caller that
// writes through a different path is a deliberate act, not an omission.
//
// The page is built by parsing the bytes that were just written, never from the
// handler's in-memory frontmatter map. Those two differ — the map holds decoded
// values (time.Time for a clock stamp, nil for a cleared key) where a build reads
// what YAML carried — so feeding the map would make an upserted row disagree
// with the same row after the next build.
func NewIndexingWriter(
	inner FileClient,
	index *Index,
	clock libtime.CurrentDateTime,
) FileClient {
	return &indexingWriter{inner: inner, index: index, clock: clock}
}

type indexingWriter struct {
	inner FileClient
	index *Index
	clock libtime.CurrentDateTime
}

// WriteFile writes the file and then applies it to the index. A failed upsert
// does not fail the write: the bytes are already in git, so reporting an error
// would invite a retry that is refused as an already-applied transition. It is
// logged instead, and the next build re-reads the page anyway.
func (w *indexingWriter) WriteFile(ctx context.Context, filePath string, content []byte) error {
	if err := w.inner.WriteFile(ctx, filePath, content); err != nil {
		return err
	}
	// Deliberately not the request's context: the write is acknowledged by git-rest
	// already, and a client hanging up must not leave the index without a row that
	// the file holds.
	w.apply(context.WithoutCancel(ctx), filePath, content)
	return nil
}

// DeleteFile deletes the file through the inner writer and then applies the
// deletion to the index. An archived page drops its archive entry; a live task
// page removes the task row. The removal functions forget the page stat
// themselves, so a restored page with the same size and mtime is re-read.
func (w *indexingWriter) DeleteFile(ctx context.Context, filePath string) error {
	if err := w.inner.DeleteFile(ctx, filePath); err != nil {
		return err
	}
	w.applyDelete(filePath)
	return nil
}

// ListFiles delegates to the inner writer. Listing is a read: it changes nothing
// in the index.
func (w *indexingWriter) ListFiles(ctx context.Context, glob string) ([]string, error) {
	return w.inner.ListFiles(ctx, glob)
}

// applyDelete removes the index row a deleted path described. A path that is
// neither an archived page nor a live task page is a no-op.
func (w *indexingWriter) applyDelete(filePath string) {
	if _, _, ok := parseArchivePath(w.index.cfg.TasksDir, filePath); ok {
		w.index.RemoveArchivePath(filePath)
		return
	}
	if w.kindOf(filePath) == "task" {
		w.index.RemoveTask(filePath)
	}
}

// apply upserts the written bytes into the index under the directory the path
// belongs to. A path outside every configured directory is not an error: the
// vault holds pages this API does not index, and writing one must still work.
func (w *indexingWriter) apply(ctx context.Context, filePath string, content []byte) {
	kind := w.kindOf(filePath)
	if kind == "" {
		return
	}
	frontmatter, err := storage.ParseFrontmatterMap(ctx, content)
	if err != nil {
		glog.Warningf(
			"index write-through: parsing %q failed, leaving it to the next build: %v",
			filePath,
			err,
		)
		return
	}
	modified := w.clock.Now().Time()
	page := domain.NewPage(
		frontmatter,
		domain.FileMetadata{
			Name:         strings.TrimSuffix(path.Base(filePath), ".md"),
			FilePath:     filepath.Join(w.index.cfg.VaultPath, filepath.FromSlash(filePath)),
			ModifiedDate: &modified,
		},
		domain.Content(string(content)),
	)
	switch kind {
	case "task":
		w.index.UpsertTask(ctx, page)
	case "goal":
		w.index.UpsertGoal(ctx, page)
	case "topic":
		w.index.UpsertTopic(ctx, page)
	}
}

// kindOf names the entity a vault-relative path belongs to, or "" when it
// belongs to none. The comparison is against the directory the index was
// configured with, so a vault that renames "25 Tasks" keeps working.
func (w *indexingWriter) kindOf(filePath string) string {
	dir := path.Dir(filePath)
	if dir == "." || dir == "/" {
		return ""
	}
	switch {
	case w.index.cfg.TasksDir != "" && dir == path.Clean(w.index.cfg.TasksDir):
		return "task"
	case w.index.cfg.GoalsDir != "" && dir == path.Clean(w.index.cfg.GoalsDir):
		return "goal"
	case w.index.cfg.TopicsDir != "" && dir == path.Clean(w.index.cfg.TopicsDir):
		return "topic"
	}
	return ""
}

// Ensure the decorator satisfies the interface both the handlers and the pull
// resolver accept.
var _ FileWriter = &indexingWriter{}

var _ FileClient = &indexingWriter{}

var _ gitrest.Client = &indexingWriter{}
