// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault/pkg/storage"
	"github.com/golang/glog"
)

// MaxCatchUpRatio bounds a warm start: when the changed set since the snapshot's
// commit names more than this share of the vault's pages, a full build is
// cheaper and is what runs. It also bounds how far a snapshot may lag.
const MaxCatchUpRatio = 0.20

// commitIDPattern matches a git object id. A snapshot's IndexedHead reaches the
// git command line, and a value beginning with "-" would be parsed as an option.
var commitIDPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// ErrSnapshotRejected reports that a persisted index was not used. The wrapped
// message names the reason; the caller answers every rejection with a full build.
var ErrSnapshotRejected = stderrors.New("index snapshot rejected")

// IndexSnapshotHeader is decoded before the body, so a snapshot from another
// build or another vault is rejected without paying for its rows.
type IndexSnapshotHeader struct {
	// Layout is the SnapshotLayout of the binary that wrote the snapshot. A
	// snapshot written under another layout is discarded, never decoded
	// best-effort.
	Layout string
	// Build is the BuildIdentity of the binary that wrote the snapshot. Rows
	// another build wrote are served only until a full rebuild has replaced them
	// (see RebuildStale): their shape is the same, but the code that computed them
	// is not.
	Build     string
	VaultName string
	VaultPath string
	TasksDir  string
	GoalsDir  string
	TopicsDir string
	// IndexedHead is the commit the rows correspond to — the base the changed-set
	// refresh diffs from on a warm start.
	IndexedHead string
	SavedAt     time.Time
	// LockEnabled records the lock-field setting the rows were projected under, so
	// a snapshot written with the feature on is never reused with it off.
	LockEnabled bool
}

// IndexSnapshotPage is one page a refresh last applied from the working tree.
type IndexSnapshotPage struct {
	Dir  string
	Name string
}

// IndexSnapshotBody is everything a build publishes, minus what is derived from
// it: the id maps and the filter sets are rebuilt from the rows on restore.
type IndexSnapshotBody struct {
	Tasks         []TaskItem
	Goals         []GoalItem
	Topics        []TopicItem
	InvalidTasks  map[string]string
	InvalidGoals  map[string]string
	InvalidTopics map[string]string
	TaskWarnings  int
	GoalWarnings  int
	TopicWarnings int
	// RefreshSeen carries the pages the last refresh applied from the working
	// tree. Without it a page that was dirty when the snapshot was written and was
	// reverted before the restart would be named by no diff and keep its dirty row.
	RefreshSeen []IndexSnapshotPage
	// Archive is the archive lookup table's distinct entries sorted by Path, and
	// ArchiveState is whether the archive was scanned. A snapshot whose state is
	// not ArchiveReady is rejected, so the caller full-builds and scans the archive.
	Archive      []ArchiveEntry
	ArchiveState ArchiveState
}

// IndexSnapshot is one persisted index.
type IndexSnapshot struct {
	Header IndexSnapshotHeader
	Body   IndexSnapshotBody
}

// IndexSnapshotKey identifies a published index state: a save is skipped while it is
// unchanged, so a quiet vault costs no writes.
type IndexSnapshotKey struct {
	generation  uint64
	indexedHead string
}

// ExportSnapshot copies the published index into a snapshot stamped with build.
// It reports false when there is nothing worth persisting: no build has
// published, or the index has no commit to diff from (a vault without git),
// which a warm start could not catch up from.
//
// It also reports false while the index serves rows another build wrote.
// Stamping those with this build would make the next restart trust them and skip
// the rebuild for good; leaving the file alone keeps the other build's stamp on
// it, so a restart mid-rebuild still has rows to serve and still rebuilds.
func (i *Index) ExportSnapshot(
	build string,
	now time.Time,
) (*IndexSnapshot, IndexSnapshotKey, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if !i.built || i.indexedHead == "" || build == "" || i.staleBuild != "" {
		return nil, IndexSnapshotKey{}, false
	}
	seen := make([]IndexSnapshotPage, 0, len(i.refreshSeen))
	for page := range i.refreshSeen {
		seen = append(seen, IndexSnapshotPage{Dir: page.dir, Name: page.name})
	}
	sort.Slice(seen, func(a, b int) bool {
		if seen[a].Dir != seen[b].Dir {
			return seen[a].Dir < seen[b].Dir
		}
		return seen[a].Name < seen[b].Name
	})
	snap := &IndexSnapshot{
		Header: IndexSnapshotHeader{
			Layout:      SnapshotLayout(),
			Build:       build,
			VaultName:   i.cfg.VaultName,
			VaultPath:   i.cfg.VaultPath,
			TasksDir:    i.cfg.TasksDir,
			GoalsDir:    i.cfg.GoalsDir,
			TopicsDir:   i.cfg.TopicsDir,
			IndexedHead: i.indexedHead,
			SavedAt:     now,
			LockEnabled: i.cfg.LockEnabled,
		},
		Body: IndexSnapshotBody{
			Tasks:         append([]TaskItem(nil), i.tasks...),
			Goals:         append([]GoalItem(nil), i.goals...),
			Topics:        append([]TopicItem(nil), i.topics...),
			InvalidTasks:  copyStringMap(i.invalidTasks),
			InvalidGoals:  copyStringMap(i.invalidGoals),
			InvalidTopics: copyStringMap(i.invalidTopics),
			TaskWarnings:  i.taskWarnings,
			GoalWarnings:  i.goalWarnings,
			TopicWarnings: i.topicWarnings,
			RefreshSeen:   seen,
			Archive:       exportArchiveEntries(i.archiveEntries),
			ArchiveState:  i.archiveState,
		},
	}
	return snap, IndexSnapshotKey{generation: i.generation, indexedHead: i.indexedHead}, true
}

// exportArchiveEntries copies the distinct archive entries sorted by Path, with
// their raw bytes detached from the index so a saved snapshot cannot alias them.
func exportArchiveEntries(entries []ArchiveEntry) []ArchiveEntry {
	out := make([]ArchiveEntry, len(entries))
	for idx, entry := range entries {
		if entry.Raw != nil {
			entry.Raw = append([]byte(nil), entry.Raw...)
		}
		out[idx] = entry
	}
	return out
}

// SnapshotKey reports the published state's key without copying it, so a saver
// can tell whether anything moved since its last write.
func (i *Index) SnapshotKey() IndexSnapshotKey {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return IndexSnapshotKey{generation: i.generation, indexedHead: i.indexedHead}
}

// ValidateSnapshotHeader checks that a header was written in this binary's row
// layout, for this vault's configuration. Every failure wraps ErrSnapshotRejected
// and names the field that differs. A header from another build is accepted: its
// rows are served while RebuildStale replaces them.
func (i *Index) ValidateSnapshotHeader(
	ctx context.Context,
	header IndexSnapshotHeader,
	build string,
) error {
	reject := func(format string, args ...interface{}) error {
		return errors.Wrapf(ctx, ErrSnapshotRejected, format, args...)
	}
	switch {
	case build == "":
		return reject("this binary has no build identity")
	case header.Layout != SnapshotLayout():
		return reject("layout %q, want %q", header.Layout, SnapshotLayout())
	case header.Build == "":
		return reject("no build identity in the snapshot")
	case header.VaultName != i.cfg.VaultName,
		header.VaultPath != i.cfg.VaultPath,
		header.TasksDir != i.cfg.TasksDir,
		header.GoalsDir != i.cfg.GoalsDir,
		header.TopicsDir != i.cfg.TopicsDir:
		return reject(
			"config identity %s|%s|%s|%s|%s, want %s|%s|%s|%s|%s",
			header.VaultName, header.VaultPath, header.TasksDir, header.GoalsDir, header.TopicsDir,
			i.cfg.VaultName, i.cfg.VaultPath, i.cfg.TasksDir, i.cfg.GoalsDir, i.cfg.TopicsDir,
		)
	case header.IndexedHead == "":
		return reject("no indexed head")
	case header.LockEnabled != i.cfg.LockEnabled:
		return reject(
			"lock enabled %t, want %t",
			header.LockEnabled,
			i.cfg.LockEnabled,
		)
	}
	return nil
}

// validateRestoredPages rejects a snapshot whose RefreshSeen names a page
// outside the configured page directories. A restored entry becomes a file path
// on the next refresh (`filepath.Join(VaultPath, Dir, Name+".md")`), so a
// tampered snapshot must not be able to point one out of the vault. The same
// rule the diff path enforces in pageFromPath applies here: a configured
// directory and a bare page name, nothing that could climb or escape.
func (i *Index) validateRestoredPages(ctx context.Context, snap *IndexSnapshot) error {
	for _, page := range snap.Body.RefreshSeen {
		if !i.restoredPageDirAllowed(page.Dir, page.Name) {
			return errors.Wrapf(
				ctx,
				ErrSnapshotRejected,
				"restored page %q names directory %q, outside the vault configuration",
				page.Name,
				page.Dir,
			)
		}
		if page.Name == "" || page.Name == "." || page.Name == ".." ||
			strings.ContainsAny(page.Name, "/\\\x00") {
			return errors.Wrapf(
				ctx,
				ErrSnapshotRejected,
				"restored page name %q is not a page name",
				page.Name,
			)
		}
	}
	for _, entry := range snap.Body.Archive {
		dateDir, name, ok := parseArchivePath(i.cfg.TasksDir, entry.Path)
		if !ok {
			return errors.Wrapf(
				ctx,
				ErrSnapshotRejected,
				"restored archive path %q is not an archive page path",
				entry.Path,
			)
		}
		if entry.Path != archivePath(i.cfg.TasksDir, dateDir, name) {
			return errors.Wrapf(
				ctx,
				ErrSnapshotRejected,
				"restored archive path %q is not canonical",
				entry.Path,
			)
		}
		if entry.Title == "" || entry.Title != name {
			return errors.Wrapf(
				ctx,
				ErrSnapshotRejected,
				"restored archive title %q is not the page name %q",
				entry.Title,
				name,
			)
		}
		if entry.Slug != slugify(name) {
			return errors.Wrapf(
				ctx,
				ErrSnapshotRejected,
				"restored archive slug %q is not the page slug %q",
				entry.Slug,
				slugify(name),
			)
		}
		if entry.SourceHead != "" && !commitIDPattern.MatchString(entry.SourceHead) {
			return errors.Wrapf(
				ctx,
				ErrSnapshotRejected,
				"restored archive source commit %q is not a commit id",
				entry.SourceHead,
			)
		}
	}
	return nil
}

// restoredPageDirAllowed reports whether a restored RefreshSeen entry names a
// configured page directory or an exact archive date directory under the tasks
// directory (the same rule pageFromPath enforces).
func (i *Index) restoredPageDirAllowed(dir, name string) bool {
	switch dir {
	case i.cfg.TasksDir, i.cfg.GoalsDir, i.cfg.TopicsDir:
		return dir != ""
	}
	if i.cfg.TasksDir == "" || name == "" {
		return false
	}
	dateDir, parsedName, ok := parseArchivePath(i.cfg.TasksDir, dir+"/"+name+".md")
	return ok && dateDir == dir && parsedName == name
}

// WarmStart serves the index from a snapshot instead of a full build: it
// validates the snapshot, checks its commit still exists and that the change set
// since it is within MaxCatchUpRatio, installs the rows, then applies only the
// changed pages through RefreshChanged. It returns the number of pages the
// catch-up applied.
//
// Any failure before the rows are installed leaves the index untouched. A failure
// of the catch-up itself (other than a partial refresh, which the refresh loop
// retries) is returned so the caller full-builds over the installed rows. Every
// error means "run a full build"; the snapshot is never served unvalidated.
func (i *Index) WarmStart(
	ctx context.Context,
	store storage.PageStorage,
	snap *IndexSnapshot,
	build string,
) (int, error) {
	if snap == nil {
		return 0, errors.Wrapf(ctx, ErrSnapshotRejected, "no snapshot")
	}
	if err := i.ValidateSnapshotHeader(ctx, snap.Header, build); err != nil {
		return 0, err
	}
	switch snap.Body.ArchiveState {
	case ArchiveReady:
	case ArchiveUnavailable, ArchiveNotLoaded:
		return 0, errors.Wrapf(
			ctx,
			ErrSnapshotRejected,
			"archive state %d is not ready; a full build must scan the archive",
			snap.Body.ArchiveState,
		)
	default:
		return 0, errors.Wrapf(
			ctx,
			ErrSnapshotRejected,
			"archive state %d is not a known state",
			snap.Body.ArchiveState,
		)
	}
	if err := i.validateRestoredPages(ctx, snap); err != nil {
		return 0, err
	}
	base := snap.Header.IndexedHead
	// The snapshot file is untrusted input to git: a value starting with "-" would
	// be read as an option (git diff --output=<path> writes a file). Only a commit
	// id reaches the command line.
	if !commitIDPattern.MatchString(base) {
		return 0, errors.Wrapf(ctx, ErrSnapshotRejected, "indexed head %q is not a commit id", base)
	}
	if _, err := gitOutput(ctx, i.cfg.VaultPath, "cat-file", "-e", base+"^{commit}"); err != nil {
		return 0, errors.Wrapf(ctx, ErrSnapshotRejected, "commit %s is gone: %v", base, err)
	}
	changed, err := ChangedSet(
		ctx,
		i.cfg.VaultPath,
		base,
		i.cfg.TasksDir,
		[]string{i.cfg.TasksDir, i.cfg.GoalsDir, i.cfg.TopicsDir},
	)
	if err != nil {
		return 0, errors.Wrapf(ctx, ErrSnapshotRejected, "change set since %s: %v", base, err)
	}
	liveTotal := len(snap.Body.Tasks) + len(snap.Body.Goals) + len(snap.Body.Topics)
	total := liveTotal + len(snap.Body.Archive)
	// An empty vault's snapshot has total 0; with no changed pages it is valid
	// and must not be discarded (0 > 0 is false). Any changed page on an empty
	// snapshot exceeds the cap and falls back to a full build, as before.
	if float64(len(changed)) > MaxCatchUpRatio*float64(total) {
		return 0, errors.Wrapf(
			ctx,
			ErrSnapshotRejected,
			"%d changed page(s) since %s exceed %.0f%% of %d",
			len(changed), base, MaxCatchUpRatio*100, total,
		)
	}
	// A snapshot with no live rows is only valid when the vault really has no
	// live pages at that commit; an empty live body against a vault whose live
	// pages exist is a corrupt snapshot and must full-build rather than serve an
	// empty index. Archive entries do not count as live rows, so a snapshot
	// carrying archive rows but no live rows cannot skip this guard.
	if liveTotal == 0 {
		if err := i.validateEmptySnapshot(ctx, base); err != nil {
			return 0, err
		}
	}

	i.installSnapshot(snap, build)
	// The catch-up does not gate on a fingerprint, so it skips the walk.
	_, parsed, err := i.RefreshChangedNoFingerprint(ctx, store)
	if err != nil && !stderrors.Is(err, ErrPartialRefresh) {
		return parsed, errors.Wrapf(ctx, err, "catch-up from %s", base)
	}
	return parsed, nil
}

// validateEmptySnapshot rejects an empty snapshot when the vault has pages at
// its indexed commit. An empty body is only trustworthy for a vault that
// genuinely has no pages there; anything else is a corrupt snapshot. Only .md
// files are pages — the index lists no other file — so a placeholder such as
// .gitkeep in a page directory must not turn an empty vault into a rejection.
func (i *Index) validateEmptySnapshot(ctx context.Context, base string) error {
	scoped := make([]string, 0, 3)
	for _, dir := range []string{i.cfg.TasksDir, i.cfg.GoalsDir, i.cfg.TopicsDir} {
		if dir != "" {
			scoped = append(scoped, dir)
		}
	}
	if len(scoped) == 0 {
		return nil
	}
	args := append([]string{"ls-tree", "-r", "--name-only", "-z", base, "--"}, scoped...)
	output, err := gitOutput(ctx, i.cfg.VaultPath, args...)
	if err != nil {
		return errors.Wrapf(ctx, ErrSnapshotRejected, "empty snapshot page check: %v", err)
	}
	for _, path := range strings.Split(output, "\x00") {
		if _, _, archivePage := parseArchivePath(i.cfg.TasksDir, path); archivePage {
			// An archived page is not a live row; an all-archived vault has no
			// live pages to reject an empty live snapshot for.
			continue
		}
		if strings.HasSuffix(path, ".md") {
			return errors.Wrapf(
				ctx,
				ErrSnapshotRejected,
				"empty snapshot for a vault with pages at %s",
				base,
			)
		}
	}
	return nil
}

// installSnapshot swaps the snapshot's rows in and rebuilds the derived maps. It
// does not mark the index built: only the catch-up that follows makes the rows
// current, and markRefreshed is what records that. Rows another build wrote are
// marked stale, which is what schedules their rebuild and blocks their export.
func (i *Index) installSnapshot(snap *IndexSnapshot, build string) {
	i.buildMu.Lock()
	defer i.buildMu.Unlock()

	body := snap.Body
	taskByID := make(map[string]int, len(body.Tasks)*3)
	sets := newTaskSets()
	for idx, item := range body.Tasks {
		registerTask(taskByID, sets, item, idx)
	}
	goalByID := make(map[string]int, len(body.Goals)*3)
	for idx, item := range body.Goals {
		registerGoalKeys(goalByID, item, idx)
	}
	topicByID := make(map[string]int, len(body.Topics)*3)
	for idx, item := range body.Topics {
		registerTopicKeys(topicByID, item, idx)
	}
	seen := i.snapshotRefreshSeen(body.RefreshSeen)
	archiveByPath := restoreArchive(body.Archive)

	i.mu.Lock()
	i.generation++
	// A restored set counts as published: a later full build must diff against
	// these rows and announce only what changed, exactly as after a cold build.
	i.publishes++
	i.tasks = body.Tasks
	i.resetTaskChangesLocked()
	i.taskByID = taskByID
	i.taskSets = sets
	i.invalidTasks = nonNilStringMap(body.InvalidTasks)
	i.taskWarnings = body.TaskWarnings
	i.goals = body.Goals
	i.goalByID = goalByID
	i.invalidGoals = nonNilStringMap(body.InvalidGoals)
	i.goalWarnings = body.GoalWarnings
	i.topics = body.Topics
	i.topicByID = topicByID
	i.invalidTopics = nonNilStringMap(body.InvalidTopics)
	i.topicWarnings = body.TopicWarnings
	i.setArchiveLocked(archiveByPath)
	i.archiveState = body.ArchiveState
	i.refreshSeen = seen
	i.refreshStat = map[changedPage]PageFileState{}
	i.builtAt = i.clock.Now().Time()
	i.indexedHead = snap.Header.IndexedHead
	i.head = snap.Header.IndexedHead
	i.staleBuild = ""
	if snap.Header.Build != build {
		i.staleBuild = snap.Header.Build
	}
	// Read under the lock, set after releasing it — the same order Build uses, so a
	// scrape never sees the new counts against the old index. Without this the gauge
	// stays empty after a warm start and a quiet vault never corrects it.
	counts := openTasksByState(body.Tasks)
	archiveUnreadable := len(i.archiveUnreadableList)
	archiveNonTerminal := len(i.archiveNonTerminalList)
	i.mu.Unlock()

	i.metrics.SetOpenTasks(counts)
	i.metrics.SetArchiveUnreadablePages(archiveUnreadable)
	i.metrics.SetArchiveNonterminalPages(archiveNonTerminal)
}

// restoreArchive rebuilds the path-keyed archive source table from the
// snapshot's distinct entries.
func restoreArchive(entries []ArchiveEntry) map[string]ArchiveEntry {
	return archiveByPathOf(entries)
}

// snapshotRefreshSeen rebuilds the RefreshSeen map from a snapshot's entries.
func (i *Index) snapshotRefreshSeen(pages []IndexSnapshotPage) map[changedPage]struct{} {
	seen := make(map[changedPage]struct{}, len(pages))
	for _, page := range pages {
		seen[i.snapshotChangedPage(page.Dir, page.Name)] = struct{}{}
	}
	return seen
}

// snapshotChangedPage rebuilds a RefreshSeen map key from a snapshot entry,
// recovering the archive flag from the date-directory shape so a restored archive
// page matches the changed-set page the next diff produces.
func (i *Index) snapshotChangedPage(dir, name string) changedPage {
	page := changedPage{dir: dir, name: name}
	if i.cfg.TasksDir != "" {
		if dateDir, parsedName, ok := parseArchivePath(
			i.cfg.TasksDir,
			dir+"/"+name+".md",
		); ok && dateDir == dir && parsedName == name {
			page.archive = true
		}
	}
	return page
}

// IsSnapshotRejected reports whether err is a snapshot rejection rather than a
// failure of the catch-up itself; both lead to a full build, the log differs.
func IsSnapshotRejected(err error) bool {
	return stderrors.Is(err, ErrSnapshotRejected)
}

func copyStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// snapshotFileName maps a vault name onto a file name that cannot escape the
// snapshot directory.
func snapshotFileName(vaultName string) string {
	var b strings.Builder
	for _, r := range vaultName {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return "index-" + b.String() + ".gob"
}

// logSnapshotDiscard is the one line an operator greps for when a restart was
// cold: it names the vault and the reason.
func logSnapshotDiscard(vaultName string, err error) {
	glog.Warningf("index snapshot discarded for %s, full build: %v", vaultName, err)
}
