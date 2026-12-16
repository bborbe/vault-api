// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"path/filepath"
	"sort"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
)

// taskPageSet holds a commit's top-level task pages as read from the export
// stream instead of being written to disk. names are bare page names (no ".md"
// suffix) in the order os.ReadDir lists the directory; bodies maps a bare name
// to the file's bytes; modified is the export's extraction time, which stands in
// for the file modification time the disk export would have stamped.
type taskPageSet struct {
	names    []string
	bodies   map[string][]byte
	modified time.Time
}

// newTaskPageSet returns an empty set carrying the export's extraction time.
func newTaskPageSet(modified time.Time) *taskPageSet {
	return &taskPageSet{bodies: make(map[string][]byte), modified: modified}
}

// add records one captured page file. It is called from the tar reader's single
// goroutine only, so no lock is needed.
func (s *taskPageSet) add(name string, body []byte) {
	s.names = append(s.names, name)
	s.bodies[name] = body
}

// finish orders the captured names the way os.ReadDir lists the directory:
// byte-wise on the full file name, the ".md" suffix included.
func (s *taskPageSet) finish() {
	sort.Slice(s.names, func(i, j int) bool {
		return s.names[i]+".md" < s.names[j]+".md"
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
