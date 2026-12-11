// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"bytes"
	"context"
	"sort"
	"strings"

	"github.com/bborbe/errors"
)

// removeFrontmatterKeys returns content with the named top-level frontmatter
// keys removed. Every other line — the body included — is byte-identical.
//
// storage.PatchFrontmatter cannot express a removal: it renders a nil value as
// `key: null`, which is a key that is PRESENT with an empty value. A cleared key
// must be absent — a `running: null` row still carries a `running:` line, and a
// consumer that tests for the key's presence (or a `grep '^running:'`) reads it
// as set. The DELETE route therefore strips the key's lines here instead of
// rewriting its value.
//
// The line-range rules mirror PatchFrontmatter's findTopLevelKey/continuesValue
// in vault-cli. They are duplicated rather than imported because that module
// exports no removal, and a delete must not re-serialise the whole block (which
// would re-order keys and re-quote values the caller never touched).
//
// Every loop below is bounded by the frontmatter block's line count and by the
// key list (one DELETE names one key), so none is a long-running loop and none
// needs a per-iteration ctx.Done() check.
func removeFrontmatterKeys(ctx context.Context, content []byte, keys []string) ([]byte, error) {
	if len(keys) == 0 {
		return content, nil
	}
	// Split here rather than through frontmatterBlock: that helper appends a
	// newline to a head whose closing fence is the file's last byte, so its
	// returned slice can be longer than the input and `content[len(head):]`
	// panics on exactly a frontmatter-only file with no trailing newline.
	lines := bytes.SplitAfter(content, []byte("\n"))
	if len(lines) == 0 || fenceLine(lines[0]) != "---" {
		return nil, errors.Errorf(ctx, "no frontmatter found")
	}
	closing := -1
	for i := 1; i < len(lines); i++ {
		if fenceLine(lines[i]) == "---" {
			closing = i
			break
		}
	}
	if closing < 0 {
		return nil, errors.Errorf(ctx, "no closing frontmatter fence")
	}
	inner := make([]string, 0, closing-1)
	for _, line := range lines[1:closing] {
		inner = append(inner, strings.TrimSuffix(string(line), "\n"))
	}
	body := bytes.Join(lines[closing+1:], nil)
	for _, key := range keys {
		start, end, found := topLevelKeyRange(inner, key)
		if !found {
			continue
		}
		// The three-index slice caps the append: without it the copy would write
		// into inner's backing array and corrupt the lines after the key.
		inner = append(inner[:start:start], inner[end:]...)
	}
	rendered := "---\n"
	if len(inner) > 0 {
		rendered += strings.Join(inner, "\n") + "\n"
	}
	rendered += "---\n"
	return append([]byte(rendered), body...), nil
}

// topLevelKeyRange returns the half-open line range [start, end) occupied by the
// top-level key in lines, where start is the first line beginning with `key:`
// at column zero. A longer key that merely starts with the same text
// (`status_detail` against `status`) does not match, because the colon is part
// of the prefix.
func topLevelKeyRange(lines []string, key string) (int, int, bool) {
	prefix := key + ":"
	for start, line := range lines {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		end := start + 1
		for end < len(lines) && continuesTopLevelValue(lines, end) {
			end++
		}
		return start, end, true
	}
	return 0, 0, false
}

// continuesTopLevelValue reports whether lines[index] belongs to the value
// introduced by a top-level key. An indented line does. A blank line does only
// when the next non-blank line is indented, so a blank line inside a nested
// value stays part of it while a separator before a sibling key ends it.
func continuesTopLevelValue(lines []string, index int) bool {
	line := lines[index]
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
		return true
	}
	if strings.TrimSpace(line) != "" {
		return false
	}
	for i := index + 1; i < len(lines); i++ {
		next := lines[i]
		if strings.TrimSpace(next) != "" {
			return strings.HasPrefix(next, " ") || strings.HasPrefix(next, "\t")
		}
	}
	return false
}

// clearedKeys returns the recorded removals in a stable order, so a file with
// more than one cleared key renders the same way every time.
func clearedKeys(cleared map[string]bool) []string {
	if len(cleared) == 0 {
		return nil
	}
	keys := make([]string, 0, len(cleared))
	for key := range cleared {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
