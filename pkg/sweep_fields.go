// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// The two body-derived fields the sweep gate's stall rule reads are computed
// here rather than in the consumer because the consumer's version needs the
// page body, and the body is not on the list projection. Reading it back one
// page at a time is an N+1 over the tracked set: measured 2026-12-12 at ~16 ms
// of CPU per admitted row on top of a ~0.85 s fixed cost for the list, which is
// what pushed a 195-task render to 3.47 CPU-s against a 2.01 bar.
//
// The index already holds every page's body at build time (taskItem is handed
// the parsed *domain.Page), so computing these there costs no additional read
// and the list route pays nothing per request.
//
// ⚠️ These are ports of `claude-supervisor/pkg/sweepgate`'s ProgressHash and
// CheckboxCount, not independent implementations. The sweep compares its own
// reading of a page against the one served here, so a divergence is a silent
// wrong verdict rather than a visible error: the two must stay byte-identical,
// which is what `sweep_fields_test.go`'s golden cases pin.

// progressHeaderRe matches the H1 that opens the Progress section. `\s*\n`
// tolerates trailing spaces and keeps the heading's own newline out of the body.
var progressHeaderRe = regexp.MustCompile(`\A# Progress\s*\n`)

// progressHeading is the literal every match of progressHeaderRe starts with.
const progressHeading = "# Progress"

// checkboxRe matches an unchecked, ticked or partial task box at the start of a
// list item. Group 1 is the box's state character.
var checkboxRe = regexp.MustCompile(`^\s*-\s*\[([ xX/])\]`)

// struckRowRe matches a struck-through row: a task whose title has been struck
// but whose box was left unchecked. Its box is not counted — the row is retired,
// so counting it would make a finished section read as unfinished forever.
var struckRowRe = regexp.MustCompile(`^\s*-\s*\[ \]\s*~~\[\[[^\]]+\]\]~~`)

// progressHash is the sha256 of the page's `# Progress` section body, hex, first
// 16 characters. A page with no Progress section, or an empty one, hashes the
// empty string — so "the section never existed" and "the section never moved"
// are the same signal, which is the intended reading: both mean the row has
// recorded no progress.
//
// It is served on the task list because the stall rule compares it between two
// ticks: a row whose hash is unchanged has not been worked, however much its
// frontmatter moved.
func ProgressHash(text string) string {
	body, _ := cutProgressSection(text)
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])[:16]
}

// CheckboxCount renders the page's ticked-vs-total checkbox tally as `n/m`,
// optionally scoped to a `# <section>`.
//
// A section with no boxes, or an absent section, returns `—`: the label reads an
// em dash rather than `0/0`, so "this row declares no work" stays distinguishable
// from "this row's work is untouched".
//
// section is the empty string for every caller today — the task list serves the
// whole-page tally. The scoped form is carried so this stays a line-for-line port
// of the sweep's rule; a second, narrower copy of it is how the two readings
// drift.
func CheckboxCount(text, section string) string {
	body := text
	if section != "" {
		header := regexp.MustCompile(`(?m)^# ` + regexp.QuoteMeta(section) + `\s*\n`)
		extracted, ok := cutSection(text, header, []string{"\n# "})
		if !ok {
			return "—"
		}
		body = extracted
	}
	boxes := make([]string, 0)
	for _, line := range strings.Split(body, "\n") {
		hit := checkboxRe.FindStringSubmatch(line)
		if hit == nil || struckRowRe.MatchString(line) {
			continue
		}
		boxes = append(boxes, hit[1])
	}
	if len(boxes) == 0 {
		return "—"
	}
	ticked := 0
	for _, box := range boxes {
		if box == "x" || box == "X" {
			ticked++
		}
	}
	return fmt.Sprintf("%d/%d", ticked, len(boxes))
}

// cutProgressSection returns the body of the page's `# Progress` section: the
// text after its heading, up to the next H1 heading.
//
// The boundary is markdown-aware in two ways a plain `\n# ` cut is not: a `## `
// (or deeper) sub-heading stays inside the section, and a `# ` line inside a
// fenced code block is content, not a heading. A Progress section built from
// sub-headings routinely carries fenced shell output whose comment lines start
// with `# `; reading one of those as the section's end freezes the hash at that
// line, so every later append — the documented recovery from a stalled row —
// leaves the stall signal unmoved.
func cutProgressSection(text string) (string, bool) {
	// The regexp runs only where the literal heading starts a line. Scanning the
	// whole page with it was a quarter of a full rebuild's CPU (measured 2026-12-24
	// on 41k pages); a substring search finds the same place for almost nothing.
	for offset := 0; ; {
		at := strings.Index(text[offset:], progressHeading)
		if at < 0 {
			return "", false
		}
		at += offset
		if at == 0 || text[at-1] == '\n' {
			if loc := progressHeaderRe.FindStringIndex(text[at:]); loc != nil {
				return progressBodyEnd(text[at+loc[1]:]), true
			}
		}
		offset = at + len(progressHeading)
	}
}

// progressBodyEnd trims a section body at the first H1 heading outside a fenced
// code block.
func progressBodyEnd(body string) string {
	var (
		fenceChar byte
		fenceLen  int
		offset    int
	)
	for _, line := range strings.SplitAfter(body, "\n") {
		if ch, n, ok := fenceRun(line); ok {
			switch {
			case fenceChar == 0:
				fenceChar, fenceLen = ch, n
			case ch == fenceChar && n >= fenceLen:
				fenceChar, fenceLen = 0, 0
			}
		} else if fenceChar == 0 && strings.HasPrefix(line, "# ") {
			// The heading's own line starts at offset; the newline before it
			// belongs to the section body's end.
			end := offset
			if end > 0 && body[end-1] == '\n' {
				end--
			}
			return body[:end]
		}
		offset += len(line)
	}
	return body
}

// fenceRun reports the fence marker a line opens or closes: at least three
// consecutive backticks or tildes as the line's first non-space characters.
func fenceRun(line string) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	return ch, n, true
}

// cutSection returns the body after a header match, up to the earliest terminator.
func cutSection(text string, header *regexp.Regexp, terminators []string) (string, bool) {
	loc := header.FindStringIndex(text)
	if loc == nil {
		return "", false
	}
	body := text[loc[1]:]
	end := len(body)
	for _, terminator := range terminators {
		if idx := strings.Index(body, terminator); idx >= 0 && idx < end {
			end = idx
		}
	}
	return body[:end], true
}
