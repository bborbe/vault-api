// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"
)

// ArchiveState reports whether the archive table has been scanned successfully.
type ArchiveState int

const (
	// ArchiveNotLoaded is the zero value: no archive scan has run yet, so a
	// lookup that misses the live rows must fail closed rather than answer 404.
	ArchiveNotLoaded ArchiveState = iota
	// ArchiveReady means the archive folder was scanned (or was absent) and the
	// table describes the archive as it stood at the scan.
	ArchiveReady
	// ArchiveUnavailable means the archive scan failed; the archive table is empty
	// and a lookup that misses the live rows must fail closed.
	ArchiveUnavailable
)

// ArchiveEntry is one archived task page's small lookup record. It deliberately
// carries no body and no full TaskItem: the archive is held as a lookup table,
// and the page itself is read from disk only when a request needs it.
type ArchiveEntry struct {
	// TaskIdentifier is the page's task_identifier frontmatter value, empty when
	// the page was unreadable or carried none.
	TaskIdentifier string
	// Title is the page's filename stem.
	Title string
	// Slug is slugify(Title), the path-based identifier the live task table uses.
	Slug string
	// Path is the vault-relative archived path with forward slashes, for example
	// "25 Tasks/archive/2026/12/01/Beta.md".
	Path string
	// Status is the normalised task status, empty when the page is unreadable.
	Status string
	// Unreadable marks a page whose frontmatter could not be parsed or whose
	// status is absent or unknown. It is never dropped from the table.
	Unreadable bool
	// Raw holds the page bytes for an unreadable entry, so an identifier carried
	// only in broken frontmatter can still be matched. Only the frontmatter region
	// is searched. Nil for readable entries.
	Raw []byte
	// SourceHead is the commit the entry was scanned from when the archive table
	// came from a git export; empty when it came from the working tree. On-demand
	// reads use the same source the entry was scanned from.
	SourceHead string
}

// ParseArchivePath matches one vault-relative path against the exact archive
// layout <tasksDir>/archive/YYYY/MM/DD/<name>.md. It returns the vault-relative
// date directory, the bare filename stem and whether the path matched. Anything
// else under the tasks directory is rejected.
func ParseArchivePath(tasksDir, rel string) (dateDir, name string, ok bool) {
	return parseArchivePath(tasksDir, rel)
}

// parseArchivePath matches one vault-relative path against the exact archive
// layout <tasksDir>/archive/YYYY/MM/DD/<name>.md. It returns the vault-relative
// date directory, the bare filename stem and whether the path matched. Anything
// else under the tasks directory is rejected.
func parseArchivePath(tasksDir, rel string) (dateDir, name string, ok bool) {
	dir := archiveTasksDir(tasksDir)
	if dir == "" {
		return "", "", false
	}
	rel = strings.TrimPrefix(rel, "/")
	prefix := dir + "/archive/"
	if !strings.HasPrefix(rel, prefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(rel, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) != 4 {
		return "", "", false
	}
	year, month, day, file := parts[0], parts[1], parts[2], parts[3]
	if !isASCIIDigits(year, 4) || !isASCIIDigits(month, 2) || !isASCIIDigits(day, 2) {
		return "", "", false
	}
	if !strings.HasSuffix(file, ".md") {
		return "", "", false
	}
	stem := strings.TrimSuffix(file, ".md")
	if !validArchiveName(stem) {
		return "", "", false
	}
	return path.Join(dir, "archive", year, month, day), stem, true
}

// archivePath builds the vault-relative archived page path from the tasks
// directory, the date directory and the bare stem, so the path shape is defined
// in one place. dateDir may be either the full vault-relative date directory
// ("25 Tasks/archive/2026/12/01") or the date subpath ("2026/12/01").
func archivePath(tasksDir, dateDir, name string) string {
	dir := archiveTasksDir(tasksDir)
	date := strings.ReplaceAll(dateDir, "\\", "/")
	if dir != "" && !strings.HasPrefix(date, dir+"/") {
		date = path.Join(dir, "archive", date)
	}
	return path.Join(date, name+".md")
}

// archiveTasksDir returns the configured tasks directory in the vault-relative
// slash form the archive layout matcher expects: cleaned of a leading "./" and
// trailing slashes, matching how pageDirKind and the emitter normalise it.
func archiveTasksDir(tasksDir string) string {
	cleaned := path.Clean(strings.ReplaceAll(tasksDir, "\\", "/"))
	if cleaned == "." || cleaned == "/" {
		return ""
	}
	return strings.Trim(cleaned, "/")
}

func isASCIIDigits(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for idx := 0; idx < len(value); idx++ {
		if value[idx] < '0' || value[idx] > '9' {
			return false
		}
	}
	return true
}

func validArchiveName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return !strings.Contains(name, "..")
}

// scanArchive reads the archive pages under <root>/<tasksDir>/archive from disk
// and returns the lookup table keyed the way registerTask keys live tasks
// (task_identifier when non-empty, title and slug) plus the unreadable count.
// A missing archive folder is an empty, successful scan; any other read failure
// is an error so the caller can mark the archive unavailable.
func (i *Index) scanArchive(
	ctx context.Context,
	root string,
	sourceHead string,
) ([]ArchiveEntry, int, error) {
	base := filepath.Join(root, filepath.FromSlash(i.cfg.TasksDir), "archive")
	// Lstat, not Stat: a symlinked archive root would pass IsDir under Stat while
	// WalkDir does not follow it, so the scan would report an empty, ready archive
	// and hide every page instead of failing closed.
	info, err := os.Lstat(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, errors.Wrapf(ctx, err, "stat archive directory %q", base)
	}
	if !info.IsDir() {
		return nil, 0, errors.Errorf(ctx, "archive path %q is not a directory", base)
	}
	files, err := archiveFiles(ctx, base, i.cfg.TasksDir, root)
	if err != nil {
		return nil, 0, errors.Wrapf(ctx, err, "walk archive directory %q", base)
	}
	entries := make([]ArchiveEntry, 0, len(files))
	unreadable := 0
	for idx, file := range files {
		if idx%256 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, errors.Wrapf(ctx, err, "scan archive directory %q", base)
			}
		}
		rel := relPath(root, file)
		dateDir, name, ok := parseArchivePath(i.cfg.TasksDir, rel)
		if !ok {
			continue
		}
		content, _, regular, readErr := readArchivePageFile(file)
		if readErr != nil {
			return nil, 0, errors.Wrapf(ctx, readErr, "read archived page %q", rel)
		}
		if !regular {
			continue
		}
		entry := buildArchiveEntry(ctx, i.cfg.TasksDir, dateDir, name, content, sourceHead)
		if entry.Unreadable {
			unreadable++
		}
		entries = append(entries, entry)
	}
	return entries, unreadable, nil
}

// archiveFiles collects the regular markdown files under base whose path matches
// the archive layout, sorted so a key collision is resolved deterministically by
// the later path.
func archiveFiles(ctx context.Context, base, tasksDir, root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(base, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			return nil
		}
		if _, _, ok := parseArchivePath(tasksDir, relPath(root, p)); !ok {
			return nil
		}
		_, regular, statErr := archivePageFileStats(p)
		if statErr != nil {
			return statErr
		}
		if !regular {
			return nil
		}
		files = append(files, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// archivePageFileStats applies the one rule for "is this a real archived page":
// an existing regular file, not a symlink, directory, FIFO or device. Every
// path that reads an archived page from disk — the full scan, the incremental
// refresh, the watcher, attached vaults and the on-demand read — goes through
// this helper, so no path indexes a page another path skips. Lstat is
// deliberate: Stat follows a symlink and would accept a page the scan drops.
func archivePageFileStats(path string) (os.FileInfo, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return info, false, nil
	}
	return info, true, nil
}

// readArchivePageFile reads one archived page's bytes after archivePageFileStats
// accepts it. The open is re-checked against the Lstat identity so a file
// swapped for a symlink between the two is refused rather than followed. It
// reports regular=false, with no error, for a path that is not a real archived
// page, so every caller skips it exactly as the full scan does.
func readArchivePageFile(path string) (
	content []byte, modified time.Time, regular bool, err error,
) {
	info, regular, err := archivePageFileStats(path)
	if err != nil || !regular {
		return nil, time.Time{}, false, err
	}
	// #nosec G304 -- path is built from the configured vault path and an archive
	// path the git diff, watcher or snapshot of that same vault named.
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, time.Time{}, false, nil
		}
		return nil, time.Time{}, false, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, time.Time{}, false, nil
	}
	content, err = io.ReadAll(file)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	return content, opened.ModTime(), true, nil
}

// archiveReadOutcome is what reading one archived page from disk found: a real
// page (ok), a path that is not a real archived page (not regular — the caller
// drops any entry it held for it, as the full scan would), or a read failure
// the caller retries.
type archiveReadOutcome int

const (
	archiveReadOK archiveReadOutcome = iota
	archiveReadNotRegular
	archiveReadFailed
)

// readArchiveEntry reads one archived page from disk and builds its ArchiveEntry
// the same way scanArchive does. A page whose frontmatter does not parse still
// yields an unreadable entry built from its bytes (the same rule the archive
// scan applies: never drop a page); a path that is not a regular file yields
// archiveReadNotRegular; only a genuine read failure yields archiveReadFailed so
// the caller leaves the previous entry in place.
func (i *Index) readArchiveEntry(
	ctx context.Context,
	dateDir, name, filePath string,
) (ArchiveEntry, archiveReadOutcome) {
	content, _, regular, err := readArchivePageFile(filePath)
	if err != nil {
		return ArchiveEntry{}, archiveReadFailed
	}
	if !regular {
		return ArchiveEntry{}, archiveReadNotRegular
	}
	return buildArchiveEntry(ctx, i.cfg.TasksDir, dateDir, name, content, ""), archiveReadOK
}

// buildArchiveEntry projects one archived page's content into its lookup entry.
// sourceHead records the commit the content came from when it was read from a
// git export, so the on-demand row read uses the same source.
func buildArchiveEntry(
	ctx context.Context,
	tasksDir, dateDir, name string,
	content []byte,
	sourceHead string,
) ArchiveEntry {
	entry := ArchiveEntry{
		Title:      name,
		Slug:       slugify(name),
		Path:       archivePath(tasksDir, dateDir, name),
		SourceHead: sourceHead,
	}
	frontmatter, err := storage.ParseFrontmatterMap(ctx, content)
	if err != nil {
		entry.Unreadable = true
		entry.Raw = archiveFrontmatterRegion(content)
		return entry
	}
	rawStatus := ""
	if value, present := frontmatter["status"]; present && value != nil {
		rawStatus = fmt.Sprint(value)
	}
	normalized, ok := domain.NormalizeTaskStatus(rawStatus)
	if !ok {
		entry.Unreadable = true
		entry.Raw = archiveFrontmatterRegion(content)
		return entry
	}
	entry.Status = string(normalized)
	if value, present := frontmatter["task_identifier"]; present && value != nil {
		entry.TaskIdentifier = fmt.Sprint(value)
	}
	return entry
}

// archiveKeys returns the lookup keys an archived page registers, deduplicated
// and omitting the empty task_identifier an unreadable page does not carry. The
// path is always a key, so two archived pages sharing a title and carrying no
// identifier both stay in the table: one resolves by title, the other by path.
func archiveKeys(entry ArchiveEntry) []string {
	shared := archiveSharedKeys(entry)
	keys := make([]string, 0, len(shared)+1)
	seen := make(map[string]struct{}, len(shared)+1)
	for _, key := range append(shared, entry.Path) {
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

// archiveSharedKeys returns the identifier, title and slug keys a page competes
// for with other pages. Unlike the path key these can be shared by two pages;
// the later path wins the key and a removal restores it to a surviving page.
func archiveSharedKeys(entry ArchiveEntry) []string {
	keys := make([]string, 0, 3)
	for _, key := range []string{entry.TaskIdentifier, entry.Title, entry.Slug} {
		if key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// upsertArchiveEntry replaces one archived page's lookup entries and publishes
// the archive gauges. It is the single-event counterpart of the refresh batch's
// archive upsert, used by the filesystem watcher and the attached-vault
// incremental path.
func (i *Index) upsertArchiveEntry(entry ArchiveEntry) {
	batch := i.newRefreshBatch()
	batch.upsertArchive(entry)
	batch.commit()
}

// RemoveArchivePath removes one archived page's lookup entries and publishes the
// archive gauges. It is the single-event counterpart of the refresh batch's
// archive removal and goes through it so the page stat is forgotten.
func (i *Index) RemoveArchivePath(path string) {
	batch := i.newRefreshBatch()
	batch.removeArchive(path)
	batch.commit()
}

// archiveSortedEntries returns the distinct archived pages held in byPath,
// sorted by Path. byPath holds one entry per page path, the single source of
// truth from which every lookup key, slice and count is derived.
func archiveSortedEntries(byPath map[string]ArchiveEntry) []ArchiveEntry {
	entries := make([]ArchiveEntry, 0, len(byPath))
	for _, entry := range byPath {
		if entry.Path == "" {
			continue
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(a, b int) bool {
		return entries[a].Path < entries[b].Path
	})
	return entries
}

// archiveKeyMap builds the lookup table from the distinct entries sorted by
// Path: every page registers its path key plus its identifier/title/slug keys,
// and when two pages share a shared key the later path wins. It is the one
// place lookup keys are built — the scan, the refresh, the watch path and the
// snapshot restore all go through archiveDerived — so any order of upserts and
// removes produces the same table as a full scan.
func archiveKeyMap(entries []ArchiveEntry) map[string]int {
	byID := make(map[string]int, len(entries)*4)
	for idx, entry := range entries {
		for _, key := range archiveKeys(entry) {
			byID[key] = idx
		}
	}
	return byID
}

// archiveDerived rebuilds every derived archive structure from the path-keyed
// source table: the sorted distinct entries, the lookup key map and the
// unreadable and readable non-terminal subsets. It runs once per published
// archive change; per-request readers use the slices and counts, never a
// per-request map build or sort.
func archiveDerived(byPath map[string]ArchiveEntry) (
	entries []ArchiveEntry,
	byID map[string]int,
	unreadable, nonTerminal []ArchiveEntry,
) {
	entries = archiveSortedEntries(byPath)
	byID = archiveKeyMap(entries)
	for _, entry := range entries {
		if entry.Unreadable {
			unreadable = append(unreadable, entry)
			continue
		}
		if !IsTerminalStatus(entry.Status) {
			nonTerminal = append(nonTerminal, entry)
		}
	}
	return entries, byID, unreadable, nonTerminal
}

// archiveByPathOf indexes distinct entries by their path, so a later entry for
// the same path replaces the earlier one.
func archiveByPathOf(entries []ArchiveEntry) map[string]ArchiveEntry {
	byPath := make(map[string]ArchiveEntry, len(entries))
	for _, entry := range entries {
		if entry.Path != "" {
			byPath[entry.Path] = entry
		}
	}
	return byPath
}

// setArchiveLocked replaces the archive source table and every derived
// structure. The caller holds i.mu.
func (i *Index) setArchiveLocked(byPath map[string]ArchiveEntry) {
	if byPath == nil {
		byPath = map[string]ArchiveEntry{}
	}
	entries, byID, unreadable, nonTerminal := archiveDerived(byPath)
	i.archiveByPath = byPath
	i.archiveEntries = entries
	i.archiveByID = byID
	i.archiveUnreadableList = unreadable
	i.archiveNonTerminalList = nonTerminal
	i.archiveUnreadable = len(unreadable)
	i.archiveNonTerminal = len(nonTerminal)
	i.archiveGeneration++
}

// ArchiveState reports whether the archive table is loaded and ready.
func (i *Index) ArchiveState() ArchiveState {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.archiveState
}

// GetArchivedTaskByKey resolves one archived page by its exact lookup keys only
// (task_identifier, title, slug, path). It never searches page content, so a
// title check cannot be refused by an identifier mentioned in a broken page.
func (i *Index) GetArchivedTaskByKey(id string) (ArchiveEntry, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.archivedEntryByKeyLocked(id)
}

// LookupArchivedTask resolves id and reports the archive state under ONE read
// lock, so a build that publishes an unavailable or empty archive between a
// separate state read and entry lookup can never turn into a silent miss (or a
// write taking an archived identifier as free). Every fail-closed caller uses
// this pair instead of ArchiveState() + GetArchivedTask().
func (i *Index) LookupArchivedTask(id string) (ArchiveEntry, ArchiveState, bool) {
	return i.LookupArchivedTaskAny(id)
}

// LookupArchivedTaskAny resolves the first archived page matching any of keys
// (identifier, title, slug or path) together with the archive state under one
// read lock. It lets a create match an archived occupant by its title and by the
// slug of that title without reading the table twice.
func (i *Index) LookupArchivedTaskAny(keys ...string) (ArchiveEntry, ArchiveState, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	for _, id := range keys {
		if id == "" {
			continue
		}
		if entry, ok := i.archivedEntryByKeyLocked(id); ok {
			return entry, i.archiveState, true
		}
		if i.archiveUnreadable == 0 {
			continue
		}
		for _, entry := range i.archiveUnreadableList {
			if archiveFrontmatterHasIdentifier(entry.Raw, id) {
				return entry, i.archiveState, true
			}
		}
	}
	return ArchiveEntry{}, i.archiveState, false
}

// archivedEntryByKeyLocked resolves one key against the derived key map, which
// stores a position into the immutable sorted entries slice rather than copying
// the entry for every key (four keys per archived page). The caller holds mu.
func (i *Index) archivedEntryByKeyLocked(id string) (ArchiveEntry, bool) {
	idx, ok := i.archiveByID[id]
	if !ok || idx < 0 || idx >= len(i.archiveEntries) {
		return ArchiveEntry{}, false
	}
	return i.archiveEntries[idx], true
}

// GetArchivedTask resolves one archived page by identifier, title or slug. An
// unreadable entry is also matched by a task_identifier line in its frontmatter
// region whose exact value is id (never a substring and never the body), in
// path order, so an identifier carried only in broken frontmatter still
// resolves deterministically. The fallback runs only when an unreadable entry
// exists and costs O(unreadable), not a rebuild of the table.
func (i *Index) GetArchivedTask(id string) (ArchiveEntry, bool) {
	entry, _, ok := i.LookupArchivedTask(id)
	return entry, ok
}

// ArchivedEntriesForIdentifier returns every archived page whose task_identifier
// equals id — readable entries by TaskIdentifier, unreadable entries by an exact
// task_identifier line in their frontmatter region — together with the archive
// state, under one read lock. Entries are returned in path order, so a caller
// checking that a reopened entry is the only holder of an identifier sees every
// collision deterministically.
func (i *Index) ArchivedEntriesForIdentifier(id string) ([]ArchiveEntry, ArchiveState) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if id == "" {
		return nil, i.archiveState
	}
	var matches []ArchiveEntry
	for _, entry := range i.archiveEntries {
		if entry.Unreadable {
			if archiveFrontmatterHasIdentifier(entry.Raw, id) {
				matches = append(matches, entry)
			}
			continue
		}
		if entry.TaskIdentifier == id {
			matches = append(matches, entry)
		}
	}
	return matches, i.archiveState
}

// archiveFrontmatterHasIdentifier reports whether the frontmatter region carries
// a top-level task_identifier line whose exact value is id. A quoted value is
// unquoted first; every other line is ignored, so a partial id or an id that
// appears in another field never matches. It allocates nothing.
func archiveFrontmatterHasIdentifier(region []byte, id string) bool {
	for len(region) > 0 {
		var line []byte
		if idx := bytes.IndexByte(region, '\n'); idx >= 0 {
			line, region = region[:idx], region[idx+1:]
		} else {
			line, region = region, nil
		}
		line = bytes.TrimSuffix(line, []byte("\r"))
		colon := bytes.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		key := bytes.TrimRight(line[:colon], " \t")
		if string(key) != "task_identifier" {
			continue
		}
		if string(archiveUnquoteBytes(bytes.TrimSpace(line[colon+1:]))) == id {
			return true
		}
	}
	return false
}

// archiveUnquoteBytes strips one pair of matching surrounding quotes from a
// scalar frontmatter value.
func archiveUnquoteBytes(value []byte) []byte {
	if len(value) >= 2 {
		first, last := value[0], value[len(value)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			return value[1 : len(value)-1]
		}
	}
	return value
}

// archiveFrontmatterRegion returns the leading YAML frontmatter block of a page:
// the bytes between the opening and closing `---` fences. A page without an
// opening fence has no frontmatter region; a page with an opening fence and no
// closing fence keeps lines only up to the first line that cannot be
// frontmatter, so body text is never read as frontmatter.
func archiveFrontmatterRegion(content []byte) []byte {
	const fence = "---"
	lines := bytes.SplitAfter(content, []byte("\n"))
	if len(lines) == 0 || archiveFenceLine(lines[0]) != fence {
		return nil
	}
	var region []byte
	for i := 1; i < len(lines); i++ {
		if archiveFenceLine(lines[i]) == fence {
			return region
		}
		if !archiveFrontmatterLine(lines[i]) {
			return region
		}
		region = append(region, lines[i]...)
	}
	return region
}

// archiveFrontmatterLine reports whether a line can be part of a YAML
// frontmatter block: blank, a comment, a list item, an indented continuation
// (block scalar or wrapped scalar), or a key/value line whose key has YAML key
// shape (letters, digits, `_`, `-`). A prose line whose key contains a space —
// "This line: body" — is body text, so after an unclosed fence the region stops
// there; a single-word key such as `Note:` is indistinguishable from YAML and
// stays in the region.
func archiveFrontmatterLine(line []byte) bool {
	raw := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
	// Indentation is read before trimming: a block scalar's body or a wrapped
	// scalar's continuation is indented and carries no key of its own.
	if raw != "" && (raw[0] == ' ' || raw[0] == '\t') {
		return true
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return true
	}
	if trimmed == "-" || strings.HasPrefix(trimmed, "- ") {
		return true
	}
	colon := strings.IndexByte(trimmed, ':')
	if colon <= 0 {
		return false
	}
	for i := 0; i < colon; i++ {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// archiveFenceLine returns the line without its trailing newline, or "" when it
// is indented — an indented `---` is content, never a fence.
func archiveFenceLine(line []byte) string {
	trimmed := strings.TrimSuffix(string(line), "\n")
	trimmed = strings.TrimSuffix(trimmed, "\r")
	if trimmed != strings.TrimSpace(trimmed) {
		return ""
	}
	return trimmed
}

// ArchivedEntries returns every archived entry, sorted by Path.
func (i *Index) ArchivedEntries() []ArchiveEntry {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return append([]ArchiveEntry(nil), i.archiveEntries...)
}

// ArchiveUnreadableCount returns the number of archived pages whose frontmatter
// could not be parsed or whose status is unknown.
func (i *Index) ArchiveUnreadableCount() int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.archiveUnreadable
}

// ArchiveNonTerminalCount returns the number of readable archived pages whose
// status is neither completed nor aborted.
func (i *Index) ArchiveNonTerminalCount() int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.archiveNonTerminal
}

// nonTerminalArchiveEntriesLocked returns the readable, non-terminal archive
// entries sorted by Path, or nil when there are none. The slice is immutable
// after publish and the caller holds i.mu.
func (i *Index) nonTerminalArchiveEntriesLocked() []ArchiveEntry {
	if i.archiveNonTerminal == 0 {
		return nil
	}
	return i.archiveNonTerminalList
}

// ArchivedTaskItem projects an archived task page through the same taskItem
// conversion a live page goes through, including the lock-field projection, so
// a single-task read of an archived page returns the same document shape.
func (i *Index) ArchivedTaskItem(
	ctx context.Context,
	page *domain.Page,
) (TaskItem, string, bool) {
	questions, err := openQuestionsFromContent(ctx, page.Content)
	if err != nil {
		return TaskItem{}, "parse open questions: " + err.Error(), false
	}
	return i.taskItem(page, string(page.Content), questions, i.cfg.VaultPath)
}

// archivedTaskItemFromEntry reads one archived page from the same source its
// entry was scanned from and projects it through ArchivedTaskItem. It is the
// on-demand read the list queries use for archived non-terminal rows; the built
// row is never stored on the index.
func (i *Index) archivedTaskItemFromEntry(
	ctx context.Context,
	entry ArchiveEntry,
) (TaskItem, bool) {
	page, err := i.ArchivedPage(ctx, entry)
	if err != nil {
		glog.Warningf("archive: cannot read %q: %v", entry.Path, err)
		return TaskItem{}, false
	}
	item, reason, ok := i.ArchivedTaskItem(ctx, page)
	if !ok {
		glog.Warningf("archive: cannot project %q: %s", entry.Path, reason)
		return TaskItem{}, false
	}
	ApplyArchiveEntryFields(&item, entry)
	return item, true
}

// ArchivedPage reads an archived page from the source its entry was scanned
// from: the commit recorded on the entry when the archive table came from a git
// export, otherwise the working tree through the injected storage. A dirty
// working tree therefore never supplies content for an entry read from a commit,
// and a page present at the commit still reads when it is absent on disk. It is
// the single reader of archived page content: the list queries and the handler
// both call it.
func (i *Index) ArchivedPage(ctx context.Context, entry ArchiveEntry) (*domain.Page, error) {
	if entry.SourceHead != "" {
		if !commitIDPattern.MatchString(entry.SourceHead) {
			return nil, errors.Errorf(
				ctx,
				"archived page %q has invalid source commit %q",
				entry.Path,
				entry.SourceHead,
			)
		}
		content, err := gitOutput(
			ctx, i.cfg.VaultPath, "show", entry.SourceHead+":"+entry.Path,
		)
		if err != nil {
			return nil, errors.Wrapf(
				ctx, err, "read archived page %s at %s", entry.Path, entry.SourceHead,
			)
		}
		return i.archivePageFromContent(
			ctx, entry, []byte(content), i.archiveGitModified(),
		)
	}
	filePath := filepath.Join(i.cfg.VaultPath, filepath.FromSlash(entry.Path))
	content, modified, regular, err := readArchivePageFile(filePath)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "read archived page %s", entry.Path)
	}
	if !regular {
		return nil, errors.Errorf(
			ctx, "archived page %s is not a regular file", entry.Path,
		)
	}
	return i.archivePageFromContent(ctx, entry, content, modified)
}

// archiveGitModified is the stamp a git-exported archived page carries: the
// build that published its rows, the same shared stamp the export build gives
// its live rows. verifiedAt is not used because Verify advances it without a
// page change, which would make updated_since match on every tick.
func (i *Index) archiveGitModified() time.Time {
	i.mu.RLock()
	stamp := i.builtAt
	verified := i.verifiedAt
	i.mu.RUnlock()
	if stamp.IsZero() {
		return verified
	}
	return stamp
}

// archiveRescanInterval bounds how often an ordinary refresh retries a failed or
// not-yet-run archive scan, so an archive that becomes readable recovers without
// a full build while a permanently broken archive does not cost a scan per tick.
const archiveRescanInterval = time.Minute

// retryArchiveScan re-runs the archive scan while the archive state is not ready,
// at most once per archiveRescanInterval. The failure table says an unavailable
// archive waits for the next successful scan; a refresh tick is that scan, so
// the state does not stick until the next full build. On success the table is
// replaced with the scan and the generation bumps so a cached list is rebuilt.
func (i *Index) retryArchiveScan(ctx context.Context) {
	i.mu.RLock()
	state := i.archiveState
	last := i.archiveScanAttempt
	clock := i.clock
	i.mu.RUnlock()
	if state == ArchiveReady {
		return
	}
	now := clock.Now().Time()
	if !last.IsZero() && now.Sub(last) < archiveRescanInterval {
		return
	}
	i.mu.Lock()
	if i.archiveState == ArchiveReady ||
		(!i.archiveScanAttempt.IsZero() && now.Sub(i.archiveScanAttempt) < archiveRescanInterval) {
		i.mu.Unlock()
		return
	}
	i.archiveScanAttempt = now
	i.mu.Unlock()

	entries, _, err := i.scanArchive(ctx, i.cfg.VaultPath, "")
	if err != nil {
		glog.Warningf("archive rescan for vault %q failed: %v", i.cfg.VaultName, err)
		return
	}
	byPath := archiveByPathOf(entries)
	i.mu.Lock()
	i.generation++
	i.setArchiveLocked(byPath)
	i.archiveState = ArchiveReady
	unreadable := i.archiveUnreadable
	nonTerminal := i.archiveNonTerminal
	i.mu.Unlock()
	i.metrics.SetArchiveUnreadablePages(unreadable)
	i.metrics.SetArchiveNonterminalPages(nonTerminal)
}

// archivePageFromContent builds the page an archived entry is read as.
// modified is the working-tree file's mtime, or the build stamp for a
// git-exported entry.
func (i *Index) archivePageFromContent(
	ctx context.Context,
	entry ArchiveEntry,
	content []byte,
	modified time.Time,
) (*domain.Page, error) {
	frontmatter, err := storage.ParseFrontmatterMap(ctx, content)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "parse archived page %s", entry.Path)
	}
	return domain.NewPage(
		frontmatter,
		domain.FileMetadata{
			Name:         entry.Title,
			FilePath:     filepath.Join(i.cfg.VaultPath, filepath.FromSlash(entry.Path)),
			ModifiedDate: &modified,
		},
		domain.Content(string(content)),
	), nil
}

// ApplyArchiveEntryFields pins an archived row's identity fields to its archive
// entry so a page whose projection differs still carries the archived path and
// the entry's identifier and status. Both the list rows and the handler detail
// read call it, so the two cannot drift.
func ApplyArchiveEntryFields(item *TaskItem, entry ArchiveEntry) {
	item.Path = entry.Path
	item.Title = entry.Title
	if entry.TaskIdentifier != "" {
		item.ID = entry.TaskIdentifier
	} else {
		item.ID = entry.Slug
	}
	item.Status = entry.Status
}

// archiveListItems builds the readable non-terminal archived rows matching
// filter from the pages on disk, in entry order. An archived page that cannot be
// read is skipped and named in failed; complete is false when the context is
// done or any entry failed, so a caller that caches rows or reports a generation
// never treats a row set with a missing archived row as complete. The list
// itself still answers with the readable rows: spec 003 Desired Behavior 4
// limits the closed answer to an id lookup and a create/reopen, and the live
// task path stays untouched.
func (i *Index) archiveListItems(
	ctx context.Context,
	entries []ArchiveEntry,
	filter TaskFilter,
) (items []TaskItem, failed []ArchiveEntry, complete bool) {
	if len(entries) == 0 {
		return nil, nil, true
	}
	items = make([]TaskItem, 0, len(entries))
	for _, entry := range entries {
		if ctx.Err() != nil {
			return items, failed, false
		}
		item, ok := i.archivedTaskItemFromEntry(ctx, entry)
		if !ok {
			failed = append(failed, entry)
			continue
		}
		if !taskMatchesFilter(item, filter) {
			continue
		}
		items = append(items, item)
	}
	return items, failed, len(failed) == 0
}

// taskMatchesFilter applies the TaskFilter predicates to one task row, matching
// the semantics the live index sets use.
func taskMatchesFilter(item TaskItem, filter TaskFilter) bool {
	if !taskMatchesScope(item, filter) {
		return false
	}
	return taskMatchesRow(item, filter)
}

// taskMatchesScope applies the lookup-set predicates: assignee, vault, status,
// phase, goal, cluster, task type and short id.
func taskMatchesScope(item TaskItem, filter TaskFilter) bool {
	if filter.Assignee != "" && item.Assignee != filter.Assignee {
		return false
	}
	if filter.Vault != "" && item.Vault != filter.Vault {
		return false
	}
	if len(filter.Statuses) > 0 && !containsString(filter.Statuses, item.Status) {
		return false
	}
	if len(filter.Phases) > 0 && !containsString(filter.Phases, item.Phase) {
		return false
	}
	if filter.Goal != "" && !taskHasGoal(item, filter.Goal) {
		return false
	}
	if filter.Cluster != "" && (item.Cluster == nil || *item.Cluster != filter.Cluster) {
		return false
	}
	if len(filter.TaskTypes) > 0 &&
		(item.TaskType == "" || !containsString(filter.TaskTypes, item.TaskType)) {
		// Live rows never register an empty task type, so an archived row with
		// none never matches a TaskTypes filter (including [""] = match nothing).
		return false
	}
	if filter.ShortID != "" && item.ShortID != filter.ShortID {
		return false
	}
	return true
}

// taskMatchesRow applies the per-row predicates: updated_since, flag, running
// and due.
func taskMatchesRow(item TaskItem, filter TaskFilter) bool {
	if !updatedSince(item, filter.UpdatedSince) {
		return false
	}
	if filter.Flag != nil && item.Flag != *filter.Flag {
		return false
	}
	if filter.Running != nil && item.Running != *filter.Running {
		return false
	}
	if filter.DueNow && !dueAt(item, filter.Now) {
		return false
	}
	return true
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func taskHasGoal(item TaskItem, goal string) bool {
	wanted := goalKey(goal)
	for _, candidate := range item.Goals {
		if goalKey(candidate) == wanted {
			return true
		}
	}
	return false
}
