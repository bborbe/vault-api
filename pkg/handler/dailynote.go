// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/bborbe/vault-cli/pkg/ops"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/gorilla/mux"
)

// dailyNoteDateLayout is the only date form the route accepts. It is also the
// file's base name, so a date that parses but does not round-trip — `2026-02-30`
// parses to March 2nd — is refused rather than silently writing another day's page.
const dailyNoteDateLayout = "2006-01-02"

// dailyNoteAction names what a write did, so a caller can tell an insert from a
// replace without re-reading the page.
type dailyNoteAction string

const (
	actionAppended  dailyNoteAction = "appended"
	actionReplaced  dailyNoteAction = "replaced"
	actionRemoved   dailyNoteAction = "removed"
	actionUnchanged dailyNoteAction = "unchanged"
)

// dailyNoteRequest is the body of PUT /api/v1/daily-notes/{date}. The zero value
// is a write, which is what a caller that omits remove means.
type dailyNoteRequest struct {
	Section string `json:"section"`
	Entry   string `json:"entry"`
	Remove  bool   `json:"remove"`
}

// dailyNoteResponse answers a write with what landed, never with the whole page:
// a daily note is a working document and echoing it back invites a caller to
// treat this route as a read.
type dailyNoteResponse struct {
	Date    string          `json:"date"`
	Path    string          `json:"path"`
	Section string          `json:"section"`
	Action  dailyNoteAction `json:"action"`
}

// registerDailyNoteRoutes mounts the daily-note write surface. An unconfigured
// daily directory mounts nothing: the route would otherwise write into a path the
// vault does not use, and a 404 is a clearer answer than a page nobody reads.
func registerDailyNoteRoutes(api *mux.Router, deps writeDeps) {
	if deps.dailyDir == "" {
		return
	}
	api.Path("/daily-notes/{date}").
		Methods(http.MethodPut).
		HandlerFunc(handlePutDailyNote(deps))
}

// handlePutDailyNote splices one entry into a daily note.
//
// The splice mirrors the one vault-cli's three daily-note-writing ops perform —
// WorkOn, Defer and Complete — rather than WriteDailyNote, which overwrites the
// whole page. Identity is the entry's leading wikilink, not the heading: an op
// rewrites *a task's own line*, so two tasks under `## Must` must not collide and
// the same task must be replaced rather than appended a second time.
func handlePutDailyNote(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		date := mux.Vars(r)["date"]
		if !validDailyNoteDate(date) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid_date",
				"reason": "date must be a calendar date in YYYY-MM-DD form",
			})
			return
		}
		relPath, ok := dailyNoteRelPath(deps.dailyDir, date)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid_date",
				"reason": "date does not resolve inside the daily-note directory",
			})
			return
		}
		var request dailyNoteRequest
		if !decodeBody(w, r, &request) {
			return
		}
		if strings.TrimSpace(request.Section) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid_body",
				"reason": "section is required",
			})
			return
		}
		target, hasTarget := entryWikilinkTarget(request.Entry)
		if !hasTarget {
			// Without a wikilink there is nothing to key on: an append would
			// duplicate on every retry, which is the one thing this route exists
			// to prevent.
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid_body",
				"reason": "entry must be a markdown line whose text begins with a [[wikilink]]",
			})
			return
		}
		current, err := readDailyNote(deps.vaultPath, relPath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error":  "read_failed",
				"reason": err.Error(),
				"path":   relPath,
			})
			return
		}
		updated, action := spliceDailyNote(
			current, date, request.Section, request.Entry, target, request.Remove,
		)
		if action != actionUnchanged {
			if err := deps.writer.WriteFile(ctx, relPath, []byte(updated)); err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{
					"error":  "git_rest_failed",
					"reason": err.Error(),
					"path":   relPath,
				})
				return
			}
		}
		writeJSON(w, http.StatusOK, dailyNoteResponse{
			Date:    date,
			Path:    relPath,
			Section: request.Section,
			Action:  action,
		})
	}
}

// validDailyNoteDate reports whether date is a real calendar date written in
// YYYY-MM-DD. The round-trip is the whole check: parsing alone accepts
// `2026-02-30` and normalizes it to another day, and it accepts `2026-1-2`,
// which would then name a file no reader looks for.
func validDailyNoteDate(date string) bool {
	parsed, err := time.Parse(dailyNoteDateLayout, date)
	if err != nil {
		return false
	}
	return parsed.Format(dailyNoteDateLayout) == date
}

// dailyNoteRelPath joins the date onto the configured daily directory and reports
// whether the result stayed inside it. The date is already validated, so this is
// a second lock on the same door: the handler must not be the only thing between
// a request and a write outside the vault.
func dailyNoteRelPath(dailyDir string, date string) (string, bool) {
	relPath := path.Join(dailyDir, date+".md")
	prefix := strings.TrimSuffix(dailyDir, "/") + "/"
	if !strings.HasPrefix(relPath, prefix) {
		return "", false
	}
	return relPath, true
}

// readDailyNote returns the page's current content, or "" when it does not exist
// yet. The read is deliberately from disk rather than through the page storage:
// the index covers tasks, goals and topics, and a daily note is in none of them,
// so a storage read would report a missing file as an error the caller must
// disambiguate.
func readDailyNote(vaultPath string, relPath string) (string, error) {
	content, err := os.ReadFile(
		filepath.Join(vaultPath, relPath),
	) //#nosec G304 -- path is validated against the configured daily dir
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(content), nil
}

// spliceDailyNote applies one entry to a page and reports what it did.
//
// Remove deletes the task's own line from the section and leaves everything else
// alone; otherwise the entry replaces the task's existing line in the section, or
// is inserted at the section's end. An absent heading appends at end of file,
// matching insertTaskIntoSection's fallback in vault-cli, so a note with no
// section headings is still writable. An absent page is created with the header
// a local daily-note op writes, so a create does not change what a fresh page
// looks like.
func spliceDailyNote(
	content string,
	date string,
	section string,
	entry string,
	target string,
	remove bool,
) (string, dailyNoteAction) {
	if content == "" {
		// A page that does not exist yet: there is nothing to splice into and
		// nothing to duplicate, so the page is the header plus the entry.
		//
		// The shape mirrors the one vault-cli's Defer op writes for a missing
		// page — `# <date>`, a blank line, the section heading, a blank line, the
		// entry, then a newline (vault-cli@1d75453:pkg/ops/defer.go:245) — so
		// porting a daily-note write onto this route does not change what a fresh
		// page looks like. The heading is the caller's section rather than Defer's
		// literal `## Should`: the bytes are identical for `section: "Should"`,
		// and any other section would otherwise be created under a heading the
		// caller did not ask for. Writing the entry without the header would make
		// the port's created page differ from the local op's.
		if remove {
			return content, actionUnchanged
		}
		return fmt.Sprintf("# %s\n\n## %s\n\n%s\n", date, section, entry), actionAppended
	}

	lines := strings.Split(content, "\n")
	start := findSectionIndex(lines, section)
	// The search window is the named section when it exists and the whole page
	// when it does not. Searching only the section would make a write against a
	// page with no such heading append on every retry — the duplicate this route
	// exists to prevent — because the line it should have replaced is still on
	// the page, just under a different heading.
	from, to := 0, len(lines)
	if start >= 0 {
		from, to = start+1, findSectionEnd(lines, start)
	}

	if remove {
		kept := make([]string, 0, len(lines))
		removed := false
		for i, line := range lines {
			if i >= from && i < to && isOwnEntry(line, target) {
				removed = true
				continue
			}
			kept = append(kept, line)
		}
		if !removed {
			return content, actionUnchanged
		}
		return strings.Join(kept, "\n"), actionRemoved
	}

	for i := from; i < to; i++ {
		if isOwnEntry(lines[i], target) {
			replaced := make([]string, len(lines))
			copy(replaced, lines)
			replaced[i] = entry
			return strings.Join(replaced, "\n"), actionReplaced
		}
	}
	if start < 0 {
		// No such heading: append at end of file, matching insertTaskIntoSection's
		// fallback in vault-cli, so a note with no headings is still writable.
		return strings.TrimRight(content, "\n") + "\n" + entry + "\n", actionAppended
	}
	inserted := make([]string, 0, len(lines)+1)
	inserted = append(inserted, lines[:to]...)
	inserted = append(inserted, entry)
	inserted = append(inserted, lines[to:]...)
	return strings.Join(inserted, "\n"), actionAppended
}

// findSectionIndex returns the line index of the section heading named section,
// or -1. Matching is case-insensitive and prefix-based, mirroring vault-cli's
// findSectionIndex so the same heading resolves the same way on both sides of the
// port.
func findSectionIndex(lines []string, section string) int {
	name := strings.ToLower(strings.TrimSpace(section))
	for i, line := range lines {
		lower := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(lower, "## "+name) || strings.HasPrefix(lower, "### "+name) {
			return i
		}
	}
	return -1
}

// findSectionEnd returns the index just past the section's last line: the next
// `##`-prefixed heading, or the end of the file.
func findSectionEnd(lines []string, sectionStartIdx int) int {
	for i := sectionStartIdx + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "##") {
			return i
		}
	}
	return len(lines)
}

// isOwnEntry reports whether line is the checkbox line belonging to target. It
// delegates the "own entry" rule to vault-cli rather than restating it: the rule
// decides which line a WorkOn flips and which line a Defer removes, and two
// copies of it would drift into a write that hits the wrong task.
func isOwnEntry(line string, target string) bool {
	matches := storage.CheckboxRegex.FindStringSubmatch(line)
	if len(matches) != 4 {
		return false
	}
	return ops.IsOwnDailyNoteEntry(matches[3], target)
}

// entryWikilinkTarget returns the wikilink target an entry line belongs to.
//
// The entry is parsed with the same decoration rule the matcher uses, so an entry
// written as `- [/] [[Task]]` or `- [x] **[[Task]]** — done` resolve to the same
// target and therefore replace the same line.
func entryWikilinkTarget(entry string) (string, bool) {
	text := strings.TrimSpace(entry)
	if matches := storage.CheckboxRegex.FindStringSubmatch(entry); len(matches) == 4 {
		text = matches[3]
	}
	trimmed := trimLeadingDecoration(text)
	if !strings.HasPrefix(trimmed, "[[") {
		return "", false
	}
	afterBrackets := trimmed[2:]
	closing := strings.Index(afterBrackets, "]]")
	if closing == -1 {
		return "", false
	}
	target := afterBrackets[:closing]
	if alias := strings.Index(target, "|"); alias != -1 {
		target = target[:alias]
	}
	if heading := strings.Index(target, "#"); heading != -1 {
		target = target[:heading]
	}
	target = strings.TrimSpace(target)
	return target, target != ""
}

// trimLeadingDecoration returns s from its first letter, digit or wikilink
// opener. It mirrors vault-cli's helper: the entry is the caller's text, so a
// leading emoji or emphasis marker must not decide whether the entry has an
// identity.
func trimLeadingDecoration(s string) string {
	for i, r := range s {
		if r == '[' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			return s[i:]
		}
	}
	return ""
}
