// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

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

// parseArchivePath matches one vault-relative path against the exact archive
// layout <tasksDir>/archive/YYYY/MM/DD/<name>.md. It returns the vault-relative
// date directory, the bare filename stem and whether the path matched. Anything
// else under the tasks directory is rejected.
func parseArchivePath(tasksDir, rel string) (dateDir, name string, ok bool) {
	dir := strings.Trim(strings.ReplaceAll(tasksDir, "\\", "/"), "/")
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
	dir := strings.Trim(strings.ReplaceAll(tasksDir, "\\", "/"), "/")
	date := strings.ReplaceAll(dateDir, "\\", "/")
	if dir != "" && !strings.HasPrefix(date, dir+"/") {
		date = path.Join(dir, "archive", date)
	}
	return path.Join(date, name+".md")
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
) (map[string]ArchiveEntry, int, error) {
	base := filepath.Join(root, filepath.FromSlash(i.cfg.TasksDir), "archive")
	info, err := os.Stat(base)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]ArchiveEntry{}, 0, nil
		}
		return nil, 0, errors.Wrapf(ctx, err, "stat archive directory %q", base)
	}
	if !info.IsDir() {
		return nil, 0, errors.Errorf(ctx, "archive path %q is not a directory", base)
	}
	files, err := archiveFiles(base, i.cfg.TasksDir, root)
	if err != nil {
		return nil, 0, errors.Wrapf(ctx, err, "walk archive directory %q", base)
	}
	byID := make(map[string]ArchiveEntry, len(files)*3)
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
		content, readErr := os.ReadFile(file)
		if readErr != nil {
			return nil, 0, errors.Wrapf(ctx, readErr, "read archived page %q", rel)
		}
		entry := buildArchiveEntry(ctx, i.cfg.TasksDir, dateDir, name, content, sourceHead)
		for _, key := range archiveKeys(entry) {
			byID[key] = entry
		}
	}
	// Count from the distinct entries so the gauge always matches the table.
	unreadable := 0
	for _, entry := range uniqueArchiveEntries(byID) {
		if entry.Unreadable {
			unreadable++
		}
	}
	return byID, unreadable, nil
}

// archiveFiles collects the regular markdown files under base whose path matches
// the archive layout, sorted so a key collision is resolved deterministically by
// the later path.
func archiveFiles(base, tasksDir, root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(base, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !entry.Type().IsRegular() {
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".md") {
			return nil
		}
		if _, _, ok := parseArchivePath(tasksDir, relPath(root, p)); ok {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// readArchiveEntry reads one archived page through the page storage and builds
// its ArchiveEntry the same way scanArchive does. A page whose frontmatter the
// storage rejects still yields an unreadable entry built from its raw bytes (the
// same rule the archive scan applies: never drop a page); only a genuine read
// failure — the file is gone or cannot be read, or the storage failed for a
// reason other than the content — reports false so the caller leaves the
// previous entry in place.
func (i *Index) readArchiveEntry(
	ctx context.Context,
	store storage.PageStorage,
	dateDir, name, filePath string,
) (ArchiveEntry, bool) {
	read, err := store.ReadPage(ctx, i.cfg.VaultPath, dateDir, name)
	if err == nil {
		return buildArchiveEntry(
			ctx, i.cfg.TasksDir, dateDir, name, []byte(read.Content), "",
		), true
	}
	// #nosec G304 -- filePath is built from the configured vault path and an
	// archive path the git diff or watcher of that same vault named.
	content, readErr := os.ReadFile(filePath)
	if readErr != nil || frontmatterParses(ctx, content) {
		return ArchiveEntry{}, false
	}
	return buildArchiveEntry(ctx, i.cfg.TasksDir, dateDir, name, content, ""), true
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
		entry.Raw = content
		return entry
	}
	rawStatus := ""
	if value, present := frontmatter["status"]; present && value != nil {
		rawStatus = fmt.Sprint(value)
	}
	normalized, ok := domain.NormalizeTaskStatus(rawStatus)
	if !ok {
		entry.Unreadable = true
		entry.Raw = content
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
	keys := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	for _, key := range []string{entry.TaskIdentifier, entry.Title, entry.Slug, entry.Path} {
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

// removeArchiveKeysByPath removes every lookup key that points at path from the
// archive table and reports whether anything was removed. An archived page
// registers several keys (identifier, title, slug), so removing or replacing one
// page must drop all of them, not only the key a lookup happened to use.
func removeArchiveKeysByPath(byID map[string]ArchiveEntry, path string) bool {
	removed := false
	for key, entry := range byID {
		if entry.Path == path {
			delete(byID, key)
			removed = true
		}
	}
	return removed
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

// removeArchivePath removes one archived page's lookup entries and publishes the
// archive gauges. It is the single-event counterpart of the refresh batch's
// archive removal.
func (i *Index) removeArchivePath(path string) {
	batch := i.newRefreshBatch()
	batch.removeArchive(path)
	batch.commit()
}

// uniqueArchiveEntries returns every distinct archived page held in byID, sorted
// by Path. The lookup table holds one value per key, so a page is deduplicated
// by its path.
func uniqueArchiveEntries(byID map[string]ArchiveEntry) []ArchiveEntry {
	byPath := make(map[string]ArchiveEntry, len(byID))
	for _, entry := range byID {
		if entry.Path == "" {
			continue
		}
		byPath[entry.Path] = entry
	}
	entries := make([]ArchiveEntry, 0, len(byPath))
	for _, entry := range byPath {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(a, b int) bool {
		return entries[a].Path < entries[b].Path
	})
	return entries
}

func countArchiveNonTerminal(byID map[string]ArchiveEntry) int {
	count := 0
	for _, entry := range uniqueArchiveEntries(byID) {
		if entry.Unreadable || IsTerminalStatus(entry.Status) {
			continue
		}
		count++
	}
	return count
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
	entry, ok := i.archiveByID[id]
	return entry, ok
}

// GetArchivedTask resolves one archived page by identifier, title or slug. An
// unreadable entry is also matched by the identifier bytes appearing in its
// frontmatter region (never its body), in path order, so an identifier carried
// only in broken frontmatter still resolves deterministically.
func (i *Index) GetArchivedTask(id string) (ArchiveEntry, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if entry, ok := i.archiveByID[id]; ok {
		return entry, true
	}
	if id == "" {
		return ArchiveEntry{}, false
	}
	needle := []byte(id)
	for _, entry := range uniqueArchiveEntries(i.archiveByID) {
		if !entry.Unreadable || len(entry.Raw) == 0 {
			continue
		}
		if bytes.Contains(archiveFrontmatterRegion(entry.Raw), needle) {
			return entry, true
		}
	}
	return ArchiveEntry{}, false
}

// archiveFrontmatterRegion returns the leading YAML frontmatter block of a page
// (the bytes between the opening and closing `---` fences). A page without an
// opening fence has no frontmatter region; a page with an opening fence and no
// closing fence is treated as all frontmatter because no body boundary exists.
func archiveFrontmatterRegion(content []byte) []byte {
	const fence = "---"
	lines := bytes.SplitAfter(content, []byte("\n"))
	if len(lines) == 0 || archiveFenceLine(lines[0]) != fence {
		return nil
	}
	for i := 1; i < len(lines); i++ {
		if archiveFenceLine(lines[i]) == fence {
			return bytes.Join(lines[1:i], nil)
		}
	}
	return bytes.Join(lines[1:], nil)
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
	return uniqueArchiveEntries(i.archiveByID)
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
// entries sorted by Path. The caller holds i.mu.
func (i *Index) nonTerminalArchiveEntriesLocked() []ArchiveEntry {
	entries := uniqueArchiveEntries(i.archiveByID)
	matched := make([]ArchiveEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Unreadable || IsTerminalStatus(entry.Status) {
			continue
		}
		matched = append(matched, entry)
	}
	return matched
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
	page, err := i.readArchivedPage(ctx, entry)
	if err != nil {
		glog.Warningf("archive: cannot read %q: %v", entry.Path, err)
		return TaskItem{}, false
	}
	item, reason, ok := i.ArchivedTaskItem(ctx, page)
	if !ok {
		glog.Warningf("archive: cannot project %q: %s", entry.Path, reason)
		return TaskItem{}, false
	}
	applyArchiveEntryFields(&item, entry)
	return item, true
}

// readArchivedPage reads an archived page from the source its entry was scanned
// from: the commit recorded on the entry when the archive table came from a git
// export, otherwise the working tree through the injected storage. A dirty
// working tree therefore never supplies content for an entry read from a commit,
// and a page present at the commit still reads when it is absent on disk.
func (i *Index) readArchivedPage(ctx context.Context, entry ArchiveEntry) (*domain.Page, error) {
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
		return i.archivePageFromContent(ctx, entry, []byte(content))
	}
	page, err := i.archivePageStore().ReadPage(
		ctx, i.cfg.VaultPath, path.Dir(entry.Path), entry.Title,
	)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "read archived page %s", entry.Path)
	}
	return page, nil
}

// archivePageFromContent builds the page a git-exported archived entry is read
// as. The modification time is the index's build time, the same shared stamp
// the export build gives its live rows.
func (i *Index) archivePageFromContent(
	ctx context.Context,
	entry ArchiveEntry,
	content []byte,
) (*domain.Page, error) {
	frontmatter, err := storage.ParseFrontmatterMap(ctx, content)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "parse archived page %s", entry.Path)
	}
	i.mu.RLock()
	modified := i.verifiedAt
	i.mu.RUnlock()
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

// archivePageStore returns the page storage the index was built with, so an
// on-demand archived page read uses the same storage and configuration as the
// live build. A fallback default storage covers an index that was never built.
func (i *Index) archivePageStore() storage.PageStorage {
	i.mu.RLock()
	store := i.archiveStore
	i.mu.RUnlock()
	if store == nil {
		return storage.NewPageStorage(storage.DefaultConfig())
	}
	return store
}

// applyArchiveEntryFields pins an archived row's identity fields to its archive
// entry so a page whose projection differs still carries the archived path and
// the entry's identifier and status.
func applyArchiveEntryFields(item *TaskItem, entry ArchiveEntry) {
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
// filter from the pages on disk, in entry order. ok is false when the context is
// done or any archived page cannot be read, so the caller never caches or
// reports a generation for a row set with a missing archived row.
func (i *Index) archiveListItems(
	ctx context.Context,
	entries []ArchiveEntry,
	filter TaskFilter,
) ([]TaskItem, bool) {
	if len(entries) == 0 {
		return nil, true
	}
	items := make([]TaskItem, 0, len(entries))
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil, false
		}
		item, ok := i.archivedTaskItemFromEntry(ctx, entry)
		if !ok {
			return nil, false
		}
		if !taskMatchesFilter(item, filter) {
			continue
		}
		items = append(items, item)
	}
	return items, true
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
	if len(filter.TaskTypes) > 0 && !containsString(filter.TaskTypes, item.TaskType) {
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
