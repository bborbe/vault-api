// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
)

// parsedExportPage is one exported task page's parse result, produced while the
// export streams past and held until the build assembles the task rows.
type parsedExportPage struct {
	name   string
	item   TaskItem
	reason string
	state  exportedTaskState
}

// captureParseFunc parses one captured task page's bytes into its projection.
// exportCommit calls it on each top-level task page as the tar stream delivers
// it, so the build never holds the vault's whole task text in memory at once.
type captureParseFunc func(
	ctx context.Context,
	root, name string,
	content []byte,
	modified time.Time,
) (TaskItem, string, exportedTaskState)

// taskPageSet holds the parsed results of a commit's top-level task pages, read
// from the export stream instead of being written to disk. pages are ordered the
// way os.ReadDir lists the directory (byte-wise on the full file name, the ".md"
// suffix included) once finish returns; modified is the export's extraction time,
// which stands in for the file modification time the disk export would have
// stamped.
type taskPageSet struct {
	mu       sync.Mutex
	pages    []parsedExportPage
	modified time.Time
}

// newTaskPageSet returns an empty set carrying the export's extraction time.
func newTaskPageSet(modified time.Time) *taskPageSet {
	return &taskPageSet{modified: modified}
}

// addParsed records one parsed page. Parse workers call it concurrently, so it
// takes the set's lock.
func (s *taskPageSet) addParsed(page parsedExportPage) {
	s.mu.Lock()
	s.pages = append(s.pages, page)
	s.mu.Unlock()
}

// finish orders the pages the way os.ReadDir lists the directory: byte-wise on
// the full file name, the ".md" suffix included.
func (s *taskPageSet) finish() {
	sort.Slice(s.pages, func(i, j int) bool {
		return s.pages[i].name+".md" < s.pages[j].name+".md"
	})
}

// parseExportedTaskPageContent parses one exported task page's bytes the way
// vault-cli's page storage does: the YAML frontmatter block into a Page plus
// the body's Open Questions section.
func parseExportedTaskPageContent(
	ctx context.Context,
	root, tasksDir, name string,
	content []byte,
	modified *time.Time,
) (*domain.Page, []domain.OpenQuestion, error) {
	data, err := storage.ParseFrontmatterMap(ctx, content)
	if err != nil {
		return nil, nil, errors.Wrapf(ctx, err, "parse frontmatter %s", name)
	}
	page := domain.NewPage(
		data,
		domain.FileMetadata{
			Name:         name,
			FilePath:     filepath.Join(root, tasksDir, name+".md"),
			ModifiedDate: modified,
		},
		domain.Content(content),
	)
	questions, err := openQuestionsFromContent(ctx, page.Content)
	if err != nil {
		return nil, nil, errors.Wrapf(ctx, err, "parse open questions %s", name)
	}
	return page, questions, nil
}
