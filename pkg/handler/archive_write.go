// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
)

// ArchiveSweepLog records one Warning line per sweep condition the sweep could
// not act on. It is a variable rather than a direct glog call, matching
// MergeCallerLog, so specs can assert the line without depending on glog's
// sinks. Production never reassigns it.
var ArchiveSweepLog = glog.Warningf

// taskIdentifierFromMap returns a page's task_identifier frontmatter value, or
// "" when the key is absent or nil. It never renders a missing value as
// "<nil>".
func taskIdentifierFromMap(frontmatter map[string]any) string {
	raw, present := frontmatter["task_identifier"]
	if !present || raw == nil {
		return ""
	}
	return fmt.Sprint(raw)
}

// deleteArchivedCopy deletes an archived page through writer. A 404 counts as
// success because the copy is already gone.
func deleteArchivedCopy(ctx context.Context, writer gitrest.Client, archivedPath string) error {
	err := writer.DeleteFile(ctx, archivedPath)
	if err == nil || isNotFoundStatus(err) {
		return nil
	}
	return err
}

// isNotFoundStatus reports whether err is a git-rest StatusError with status 404.
func isNotFoundStatus(err error) bool {
	var statusErr *gitrest.StatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound
}

// indexWrittenTask upserts the page a write just landed into index, parsing the
// bytes that landed so the row matches what a build would read.
func indexWrittenTask(
	ctx context.Context,
	index *vaultapi.Index,
	clock libtime.CurrentDateTime,
	livePath string,
	rendered []byte,
) {
	if index == nil {
		return
	}
	frontmatter, err := storage.ParseFrontmatterMap(ctx, rendered)
	if err != nil {
		glog.Warningf(
			"index write-through: parsing %q failed, leaving it to the next build: %v",
			livePath,
			err,
		)
		return
	}
	cfg := index.Config()
	modified := clock.Now().Time()
	index.UpsertTask(ctx, domain.NewPage(
		frontmatter,
		domain.FileMetadata{
			Name:         strings.TrimSuffix(path.Base(livePath), ".md"),
			FilePath:     filepath.Join(cfg.VaultPath, filepath.FromSlash(livePath)),
			ModifiedDate: &modified,
		},
		domain.Content(string(rendered)),
	))
}

// sweepArchiveAfterWrite deletes leftover archived copies of a live page that
// the index may still describe. force skips the index gate and the identifier
// match for a reopen or a move-back, where an archive copy is known or possible
// even when the index and the local working tree are stale: on force every
// canonical same-title copy returned by ListFiles is deleted without reading its
// content (git-rest's tree may hold a copy the local tree has not fetched yet).
// A plain write keeps the identifier match so another task's same-title archived
// page is never deleted. A ListFiles failure is logged and the write still
// succeeds.
func sweepArchiveAfterWrite(
	ctx context.Context,
	index *vaultapi.Index,
	writer gitrest.Client,
	livePath string,
	taskIdentifier string,
	previousIdentifier string,
	force bool,
) {
	if index == nil || writer == nil {
		return
	}
	title := strings.TrimSuffix(path.Base(livePath), ".md")
	if !force {
		if _, state, found := index.LookupArchivedTask(title); !found ||
			state != vaultapi.ArchiveReady {
			return
		}
	}
	tasksDir := index.Config().TasksDir
	glob := path.Join(tasksDir, "archive", "*", "*", "*", "*.md")
	files, err := writer.ListFiles(ctx, glob)
	if err != nil {
		ArchiveSweepLog("archive sweep for %s failed: %v", livePath, err)
		return
	}
	for _, archivedPath := range files {
		if ctx.Err() != nil {
			return
		}
		_, name, ok := vaultapi.ParseArchivePath(tasksDir, archivedPath)
		if !ok || name != title {
			continue
		}
		if !archiveSweepCopyQualifies(
			ctx, index, livePath, archivedPath, name,
			taskIdentifier, previousIdentifier, force,
		) {
			continue
		}
		if err := deleteArchivedCopy(ctx, writer, archivedPath); err != nil {
			ArchiveSweepLog(
				"archive sweep for %s: delete %s failed: %v",
				livePath,
				archivedPath,
				err,
			)
			continue
		}
		index.RemoveArchivePath(archivedPath)
	}
}

// archiveSweepCopyQualifies reports whether one canonical same-title archived
// copy may be deleted: always on the force path (a reopen or move-back, where
// the copy is not read from the possibly stale working tree), and otherwise only
// when both sides carry the same non-empty task_identifier (or the identifier
// the live page carried before an identity-changing write).
func archiveSweepCopyQualifies(
	ctx context.Context,
	index *vaultapi.Index,
	livePath, archivedPath, name string,
	taskIdentifier, previousIdentifier string,
	force bool,
) bool {
	if force {
		return true
	}
	archivedIdentifier := archivedTaskIdentifier(ctx, index, archivedPath, name)
	if archivedIdentifier == "" || taskIdentifier == "" {
		ArchiveSweepLog(
			"archive sweep for %s: %s has no task_identifier on one side; leaving it",
			livePath,
			archivedPath,
		)
		return false
	}
	return archiveSweepIdentifierMatches(archivedIdentifier, taskIdentifier, previousIdentifier)
}

// archiveSweepIdentifierMatches reports whether the archived copy's identifier
// matches the live page's current identifier or the identifier it carried before
// an identity-changing write (readdress), so a failed-delete leftover is swept.
func archiveSweepIdentifierMatches(archivedIdentifier, taskIdentifier, previousIdentifier string) bool {
	if archivedIdentifier == taskIdentifier {
		return true
	}
	return previousIdentifier != "" && archivedIdentifier == previousIdentifier
}

// archivedTaskIdentifier resolves the task_identifier of one archived page from
// the index by path, falling back to reading the page from the working tree
// when the index is stale.
func archivedTaskIdentifier(
	ctx context.Context,
	index *vaultapi.Index,
	archivedPath, name string,
) string {
	if entry, ok := index.GetArchivedTaskByKey(archivedPath); ok {
		if entry.Unreadable {
			return ""
		}
		return entry.TaskIdentifier
	}
	page, err := index.ArchivedPage(
		ctx, vaultapi.ArchiveEntry{Path: archivedPath, Title: name},
	)
	if err != nil {
		ArchiveSweepLog("archive sweep: read %s failed: %v", archivedPath, err)
		return ""
	}
	return taskIdentifierFromMap(page.RawMap())
}

// writeDocumentPage writes rendered to the document's page, moving an archived
// page back to the live folder first (write live, then delete archive). When
// the write changes the page's identity (task_identifier or title), the move
// back completes with the OLD identity first and only then writes the new one,
// so a failed delete leaves both copies carrying the same identifier and the
// next sweep can remove the leftover. It answers failures itself and returns
// whether the caller should answer success.
func (d *document) writeDocumentPage(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	rendered []byte,
) bool {
	moving := d.archivedPath != ""
	targetPath := d.item.Path
	if moving {
		targetPath = d.livePath
	}
	index := deps.indexFor(d.vault)
	oldIdentifier := archiveContentIdentifier(ctx, d.raw)
	newIdentifier := taskIdentifierFromMap(d.frontmatter)
	if moving {
		identityChanged := oldIdentifier != newIdentifier ||
			path.Base(d.archivedPath) != path.Base(targetPath)
		if !moveArchivedPageWithIdentity(
			ctx, w, deps, index, d.writer, d.archivedPath, targetPath,
			oldIdentifier, d.raw, rendered, identityChanged,
		) {
			return false
		}
		d.markMovedLive(index, targetPath)
	} else if err := d.writer.WriteFile(ctx, targetPath, rendered); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error":  "git_rest_failed",
			"reason": err.Error(),
			"path":   targetPath,
		})
		return false
	}
	sweepArchiveAfterWrite(
		ctx,
		index,
		d.writer,
		targetPath,
		newIdentifier,
		oldIdentifier,
		moving,
	)
	return true
}

// archiveContentIdentifier returns the task_identifier carried by a page's
// content, or "" when it has none or cannot be parsed.
func archiveContentIdentifier(ctx context.Context, content []byte) string {
	fm, err := storage.ParseFrontmatterMap(ctx, content)
	if err != nil {
		return ""
	}
	return taskIdentifierFromMap(fm)
}

// moveArchivedPageWithIdentity writes an archived page to livePath and removes
// the archived copy. When identityChanged, it writes oldContent first (old
// identifier/title), deletes the archived copy, and only after the delete
// succeeds writes rendered (new identity). A failed delete therefore leaves
// both copies with the old identifier and answers 500 archive_move_failed.
func moveArchivedPageWithIdentity(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	index *vaultapi.Index,
	writer gitrest.Client,
	archivedPath, livePath string,
	archivedIdentifier string,
	oldContent, rendered []byte,
	identityChanged bool,
) bool {
	if !archiveLiveOccupantFree(ctx, w, deps, index, livePath, archivedIdentifier) {
		return false
	}
	if identityChanged {
		if !writeLivePage(ctx, w, deps, index, writer, livePath, oldContent) {
			return false
		}
		if err := deleteArchivedCopy(ctx, writer, archivedPath); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error":         "archive_move_failed",
				"archived_path": archivedPath,
			})
			return false
		}
		if index != nil {
			index.RemoveArchivePath(archivedPath)
		}
		return writeLivePage(ctx, w, deps, index, writer, livePath, rendered)
	}
	if !writeLivePage(ctx, w, deps, index, writer, livePath, rendered) {
		return false
	}
	if err := deleteArchivedCopy(ctx, writer, archivedPath); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":         "archive_move_failed",
			"archived_path": archivedPath,
		})
		return false
	}
	if index != nil {
		index.RemoveArchivePath(archivedPath)
	}
	return true
}

// archiveLiveOccupantFree reports whether livePath is free or holds this same
// task's own page (matching task_identifier). A live page with another identity
// is refused with 409 task_exists naming the page that is there, so a move-back
// never overwrites another task. The index row at the path is checked first (a
// write-through row can be fresher than the local working tree in git-rest
// mode), then the file itself. The path is read from the target vault's root: an
// attached vault's page lives in the attached tree, not under the primary vault
// path.
func archiveLiveOccupantFree(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	index *vaultapi.Index,
	livePath, archivedIdentifier string,
) bool {
	if item, found := liveTaskAtPath(index, livePath); found {
		if archivedIdentifier != "" && item.ID == archivedIdentifier {
			return true
		}
		writeTaskExists(
			w, livePath,
			vaultapi.TaskItem{ID: item.ID, Status: item.Status, Path: livePath},
			true,
		)
		return false
	}
	root := deps.vaultPath
	if index != nil {
		if vaultPath := index.Config().VaultPath; vaultPath != "" {
			root = vaultPath
		}
	}
	absPath := filepath.Join(root, filepath.FromSlash(livePath))
	content, err := os.ReadFile(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return true
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "read_failed",
			"reason": err.Error(),
			"path":   livePath,
		})
		return false
	}
	fm, parseErr := storage.ParseFrontmatterMap(ctx, content)
	if parseErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "read_failed",
			"reason": parseErr.Error(),
			"path":   livePath,
		})
		return false
	}
	occupantID := taskIdentifierFromMap(fm)
	status := ""
	if raw, ok := fm["status"]; ok {
		status = fmt.Sprint(raw)
	}
	if archivedIdentifier != "" && occupantID == archivedIdentifier {
		return true
	}
	writeTaskExists(
		w, livePath,
		vaultapi.TaskItem{ID: occupantID, Status: status, Path: livePath},
		true,
	)
	return false
}

// liveTaskAtPath returns the index's live row for livePath, or false when the
// index holds no row at that exact path. It resolves the title key and then
// requires the row's path to match, so a row whose identifier shadows the title
// key at another path is ignored.
func liveTaskAtPath(index *vaultapi.Index, livePath string) (vaultapi.TaskItem, bool) {
	if index == nil {
		return vaultapi.TaskItem{}, false
	}
	title := strings.TrimSuffix(path.Base(livePath), ".md")
	item, found, _ := index.GetTask(title)
	if !found || filepath.ToSlash(item.Path) != livePath {
		return vaultapi.TaskItem{}, false
	}
	return item, true
}

// writeLivePage writes content to livePath, upserts it into the index, and
// answers 502 git_rest_failed when the write fails.
func writeLivePage(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	index *vaultapi.Index,
	writer gitrest.Client,
	livePath string,
	content []byte,
) bool {
	if err := writer.WriteFile(ctx, livePath, content); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error":  "git_rest_failed",
			"reason": err.Error(),
			"path":   livePath,
		})
		return false
	}
	indexWrittenTask(context.WithoutCancel(ctx), index, deps.clock, livePath, content)
	return true
}

// markMovedLive records that the page now lives at livePath, so the response
// and every later step name the live path rather than the archived one.
func (d *document) markMovedLive(index *vaultapi.Index, livePath string) {
	d.item.Path = livePath
	d.archivedPath = ""
	d.livePath = ""
	if index != nil {
		vaultPath := index.Config().VaultPath
		d.absPath = workingTreeDocumentAbsPath(vaultPath, livePath)
		d.absStat = statDocumentPage(d.absPath)
	}
}

// moveArchivedPageToLive writes rendered to livePath, deletes the archived copy
// and updates the index, answering failures itself. It returns false when the
// caller must stop (a 502 write failure or a 500 delete failure).
func moveArchivedPageToLive(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	index *vaultapi.Index,
	writer gitrest.Client,
	entry vaultapi.ArchiveEntry,
	livePath string,
	rendered []byte,
	frontmatter map[string]any,
	oldContent []byte,
	identityChanged bool,
) bool {
	if !moveArchivedPageWithIdentity(
		ctx, w, deps, index, writer, entry.Path, livePath,
		entry.TaskIdentifier, oldContent, rendered, identityChanged,
	) {
		return false
	}
	sweepArchiveAfterWrite(
		ctx,
		index,
		writer,
		livePath,
		taskIdentifierFromMap(frontmatter),
		entry.TaskIdentifier,
		true,
	)
	return true
}

// renderCreateDocument serialises a create's frontmatter and joins the body,
// answering 500 render_failed itself.
func renderCreateDocument(
	ctx context.Context,
	w http.ResponseWriter,
	frontmatter map[string]any,
	body string,
) (string, bool) {
	head, err := storage.SerializeFrontmatter(ctx, frontmatter, "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "render_failed",
			"reason": err.Error(),
		})
		return "", false
	}
	return head + "\n" + body, true
}

// answerArchivedOccupant answers a create whose title resolves to an archived
// page: refuse an unreadable or non-reopened match, reopen a terminal match,
// heal a non-terminal match and refuse naming the now-live path.
func answerArchivedOccupant(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	request createRequest,
	title, livePath string,
	entry vaultapi.ArchiveEntry,
) {
	if entry.Unreadable {
		writeTaskExists(w, entry.Path, archivedOccupant(entry), true)
		return
	}
	reopen := request.Reopen == reopenTerminal
	if !vaultapi.IsTerminalStatus(entry.Status) {
		if !reopen {
			writeTaskExists(w, entry.Path, archivedOccupant(entry), true)
			return
		}
		healArchivedTask(ctx, w, deps, entry, livePath)
		return
	}
	if !reopen {
		writeTaskExists(w, entry.Path, archivedOccupant(entry), true)
		return
	}
	reopenArchivedTask(ctx, w, deps, request, title, livePath, entry)
}

// healArchivedTask moves a non-terminal archived page back to the live folder
// as-is, then answers 409 naming the live path and its non-terminal status.
func healArchivedTask(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	entry vaultapi.ArchiveEntry,
	livePath string,
) {
	page, _, ok := resolveArchivedTaskItem(ctx, w, deps.index, entry)
	if !ok {
		return
	}
	frontmatter := maps.Clone(page.RawMap())
	if !moveArchivedPageToLive(
		ctx, w, deps, deps.index, deps.writer, entry, livePath,
		[]byte(page.Content), frontmatter, nil, false,
	) {
		return
	}
	evictDocumentPath(deps, deps.vaultPath, livePath)
	writeTaskExists(w, livePath, archivedOccupant(entry), true)
}

// reopenArchivedTask reopens a terminal archived page: it writes the request's
// frontmatter and body to the live path, deletes the archived copy and answers
// 200 with reopened true.
func reopenArchivedTask(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	request createRequest,
	title, livePath string,
	entry vaultapi.ArchiveEntry,
) {
	fields := request.Frontmatter
	if fields == nil {
		fields = map[string]any{}
	}
	if _, present := fields["task_identifier"]; !present && entry.TaskIdentifier != "" {
		fields["task_identifier"] = entry.TaskIdentifier
	}
	frontmatter, ok := prepareCreateFrontmatter(w, deps, fields, livePath, entry.Path)
	if !ok {
		return
	}
	rendered, ok := renderCreateDocument(ctx, w, frontmatter, request.Body)
	if !ok {
		return
	}
	identityChanged := taskIdentifierFromMap(frontmatter) != entry.TaskIdentifier ||
		path.Base(entry.Path) != path.Base(livePath)
	var oldContent []byte
	if identityChanged {
		page, _, ok := resolveArchivedTaskItem(ctx, w, deps.index, entry)
		if !ok {
			return
		}
		oldContent = []byte(page.Content)
	}
	if !moveArchivedPageToLive(
		ctx, w, deps, deps.index, deps.writer, entry, livePath,
		[]byte(rendered), frontmatter, oldContent, identityChanged,
	) {
		return
	}
	evictDocumentPath(deps, deps.vaultPath, livePath)
	writeJSON(w, http.StatusOK, TaskDocument{
		ID:              fmt.Sprint(frontmatter["task_identifier"]),
		Title:           title,
		Path:            livePath,
		Frontmatter:     frontmatter,
		Body:            request.Body,
		Reopened:        true,
		WikilinkTargets: frontmatterWikilinkTargets(frontmatter),
	})
}
