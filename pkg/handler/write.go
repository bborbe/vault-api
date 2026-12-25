// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	lib "github.com/bborbe/agent"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"
	"github.com/gorilla/mux"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/publisher"
	"github.com/bborbe/vault-api/pkg/rules"
)

// maxWriteBodyBytes caps a write request body. The bodies are a phase name, a
// status name and an approver, so anything approaching this is a mistake.
const maxWriteBodyBytes = 64 * 1024

// maxTaskBodyBytes caps a request body that carries a task's whole markdown
// content — POST /api/v1/tasks and PUT /api/v1/tasks/{id}/content. It cannot
// share maxWriteBodyBytes: that cap is sized for a phase name, a status name and
// an approver, while a task body is an entire document. A recurring task's
// rendered template routinely runs past 64 KiB — the rebuild-nuke-cluster
// schedule's body is ~199 KB — and under the shared cap every such create was
// refused with `400 invalid_body: http: request body too large`, so the task
// never materialized and the only witness was a single 400 in the consuming
// controller's log. 4 MiB leaves room for a long task document while staying far
// below maxMergeBodyBytes, which carries three complete files.
const maxTaskBodyBytes = 4 * 1024 * 1024

// publishTimeout bounds the change-event publish on the request path. The file is
// already in git by then, so waiting on a broker can only delay a response whose
// outcome is decided.
const publishTimeout = 5 * time.Second

// writeDeps is everything the write endpoints share: the index resolves an id
// to a path, the vault path supplies the original bytes, the writer sends the
// rendered file to git-rest, the clock stamps an approval, and the publisher
// turns a landed write into a change event on the task topic.
//
// differ reads a page as it exists at a committed ref. It is here because the
// read of one task is served by this same dep set, and the committed view is the
// only one that can answer "did this write land" — the working tree holds a
// write for up to a full git-rest commit window before any commit does.
type writeDeps struct {
	index         *vaultapi.Index
	store         storage.PageStorage
	vaultPath     string
	tasksDir      string
	goalsDir      string
	topicsDir     string
	vault         string
	writer        gitrest.Client
	clock         libtime.CurrentDateTime
	publisher     publisher.TaskPublisher
	gatewaySecret string
	differ        vaultapi.Differ
	// decisionRecordMu serializes a Decision Record dedup-check, path choice
	// and write so two concurrent pushes cannot both miss the dedup key or pick
	// the same collision suffix. One handler owns one mutex.
	decisionRecordMu *sync.Mutex
	// dailyDir is the vault-relative directory the daily-note route writes into.
	// It comes from the index config rather than a parameter of NewHandler for the
	// same reason goalsDir and topicsDir do: the directory is a property of the
	// vault the index was built over. An empty value disables the route — a caller
	// that serves no daily notes should not mount a write surface for one.
	dailyDir string
	// decisionsDir is the vault-relative directory the decision record pages live
	// in. It comes from the index config on the same terms as dailyDir; an empty
	// value disables GET /api/v1/decisions/{name}.
	decisionsDir string
	// objectivesDir is the vault-relative directory the objective pages live in.
	// It comes from the index config on the same terms as decisionsDir; an empty
	// value disables GET /api/v1/objectives.
	objectivesDir string
	// docCache memoises the serialised working-tree task document keyed on the
	// page's path, size and mtime. A nil cache disables it.
	docCache *documentCache
	// lock carries the git-rest lock client and the flag that gates the
	// task-file lock routes.
	lock LockDeps
}

// vaultParam returns the vault a write names, from the ?vault= query parameter.
// Empty means "the primary vault", which is what every caller that predates
// multi-vault writes sends.
func vaultParam(r *http.Request) string {
	return strings.TrimSpace(r.URL.Query().Get("vault"))
}

// isPrimaryVault reports whether a write's vault name means the primary vault.
//
// It accepts three spellings on purpose: empty (the pre-multi-vault caller), the
// name this instance stamps on change events, and the name the primary index was
// configured with. The last two are the same value unless a deployment sets
// --event-vault-name away from --vault-name — the one configuration where
// comparing against the event name alone would answer 404 for every write to the
// primary vault.
//
// The comparison is case-insensitive, like the list queries': a caller that
// derives its vault name from a config key rather than a registered name sends
// the title-cased spelling, and the reads it already makes succeed with it.
func (d writeDeps) isPrimaryVault(vault string) bool {
	return vault == "" ||
		strings.EqualFold(vault, d.vault) ||
		strings.EqualFold(vault, d.index.VaultName())
}

// writerFor returns the writer for a vault, and whether this instance has one.
// The primary vault always does. An attached vault has one only where the
// instance can reach its tree (local-write mode); the index holds that map,
// because it is the same registry that resolves the attached vaults.
func (d writeDeps) writerFor(vault string) (gitrest.Client, bool) {
	if d.isPrimaryVault(vault) {
		return d.writer, true
	}
	return d.index.AttachedWriter(vault)
}

// phaseRequest is the body of PATCH /api/v1/tasks/{id}/phase. ApprovedBy is a
// pointer so a body that carries the key at all is refused, even when blank.
type phaseRequest struct {
	Phase      string  `json:"phase"`
	ApprovedBy *string `json:"approved_by"`
}

// statusRequest is the body of PATCH /api/v1/tasks/{id}/status.
type statusRequest struct {
	Status     string  `json:"status"`
	ApprovedBy *string `json:"approved_by"`
}

// approveRequest is the body of POST /api/v1/tasks/{id}/approve.
type approveRequest struct {
	ApprovedBy string `json:"approved_by"`
}

// writeResponse is what every write endpoint answers on success. The commit SHA
// is deliberately absent: git-rest returns no SHA, and SC3 reads it from git log.
type writeResponse struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Status string `json:"status"`
	Phase  string `json:"phase"`
}

// handlePatchPhase moves a task to another phase.
func handlePatchPhase(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request phaseRequest
		if !decodeBody(w, r, &request) {
			return
		}
		if request.ApprovedBy != nil {
			writeRefusalError(w, rules.RefuseApprovalRecordWrite(), mux.Vars(r)["id"])
			return
		}
		target, ok := domain.NormalizeTaskPhase(request.Phase)
		if !ok {
			writeRefusalError(w, rules.UnknownPhase(request.Phase), mux.Vars(r)["id"])
			return
		}
		document, ok := loadDocument(ctx, w, deps, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		if err := rules.ValidateTaskPhaseTransition(
			document.phase(), document.status(), target,
		); err != nil {
			writeRefusalError(w, err, document.item.Path)
			return
		}
		document.set("phase", string(target))
		document.write(ctx, w, deps, document.item.Status, string(target))
	}
}

// handlePatchStatus moves a task to another status.
func handlePatchStatus(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request statusRequest
		if !decodeBody(w, r, &request) {
			return
		}
		if request.ApprovedBy != nil {
			writeRefusalError(w, rules.RefuseApprovalRecordWrite(), mux.Vars(r)["id"])
			return
		}
		target, ok := domain.NormalizeTaskStatus(request.Status)
		if !ok {
			writeRefusalError(w, rules.UnknownStatus(request.Status), mux.Vars(r)["id"])
			return
		}
		document, ok := loadDocument(ctx, w, deps, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		current := document.status()
		if err := rules.ValidateStatusTransition(document.phase(), current, target); err != nil {
			writeRefusalError(w, err, document.item.Path)
			return
		}
		document.set("status", string(target))
		document.write(ctx, w, deps, string(target), string(document.phase()))
	}
}

// handleApprove records an approval: it moves a task out of the approval inbox
// and writes the record, the owner and the phase in one file write. It never
// touches status — vault-cli's approve does not write status either.
//
// A task that already carries an approval record while sitting in the approval
// inbox (phase todo, or no phase on an open row) has already been approved and
// needs only the phase half of the transition: it is advanced to planning and
// the re-approval instant is recorded in reapproved_at, leaving approved_by and
// approved_at byte-identical. This mirrors vault-cli's advanceApprovedTask. A
// terminal row is never advanced — it falls through to ValidateApprove and is
// refused.
func handleApprove(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request approveRequest
		if !decodeBody(w, r, &request) {
			return
		}
		document, ok := loadDocument(ctx, w, deps, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		now := deps.clock.Now().Time()
		hasRecord := approvalRecordPresent(document.frontmatter)
		judgedPhase := rules.TaskApprovalPhase(document.phase(), document.status())
		if hasRecord &&
			judgedPhase == domain.TaskPhaseTodo &&
			!isTerminalTaskStatus(document.status()) {
			if err := rules.ValidateApprove(
				request.ApprovedBy,
				judgedPhase,
				false,
				now,
			); err != nil {
				writeRefusalError(w, err, document.item.Path)
				return
			}
			document.set("reapproved_at", now)
			document.set("phase", string(domain.TaskPhasePlanning))
			document.write(
				ctx, w, deps,
				document.item.Status, string(domain.TaskPhasePlanning),
			)
			return
		}
		if err := rules.ValidateApprove(
			request.ApprovedBy,
			judgedPhase,
			hasRecord,
			now,
		); err != nil {
			writeRefusalError(w, err, document.item.Path)
			return
		}
		document.set("approved_by", request.ApprovedBy)
		document.set("approved_at", now)
		document.set("phase", string(domain.TaskPhasePlanning))
		// The owner is fixed at approval time and only when it is missing: an
		// existing assignee is never overwritten, and the approver is the only
		// identity this API knows, so it stands in for vault-cli's currentUser.
		if document.item.Assignee == "" {
			document.set("assignee", request.ApprovedBy)
		}
		document.write(
			ctx, w, deps,
			document.item.Status, string(domain.TaskPhasePlanning),
		)
	}
}

// approvalRecordPresent reports whether a task's frontmatter carries an
// approval record, by key presence — the same rule vault-cli's
// hasApprovalRecord applies, so a present-but-empty approved_by or approved_at
// still counts as an approval.
func approvalRecordPresent(frontmatter map[string]any) bool {
	_, hasBy := frontmatter["approved_by"]
	_, hasAt := frontmatter["approved_at"]
	return hasBy || hasAt
}

// isTerminalTaskStatus reports whether a task status is finished.
func isTerminalTaskStatus(status domain.TaskStatus) bool {
	return status == domain.TaskStatusCompleted || status == domain.TaskStatusAborted
}

// document is one task file loaded for writing: the indexed projection, the raw
// bytes it was parsed from, the frontmatter map reads go through, the subset of
// keys this handler changed, and an optional replacement body. Only `changed` is
// written back, so every other byte of the frontmatter block survives the write.
//
// vault, vaultPath, tasksDir and writer name the vault the page belongs to, so
// every later step of the write — the body read, the rendered file, the change
// event — lands in that vault and never in the primary one. They are set from the
// resolution that found the page, which is why a document can only ever describe
// one vault.
type document struct {
	item        vaultapi.TaskItem
	raw         []byte
	frontmatter map[string]any
	changed     map[string]any
	vault       string
	writer      gitrest.Client
	// absPath is the page's absolute filesystem path, used to validate the
	// document cache. Empty when the path could not be resolved.
	absPath string
	// absStat is the page's size and mtime captured BEFORE its content was
	// read, so a cached response is never tagged with a stat newer than the
	// bytes it was rendered from.
	absStat documentPageStat
	// cleared names keys to remove from the block outright. It is separate from
	// changed because a removal is not a value: PatchFrontmatter renders a nil
	// value as `key: null`, which leaves the key present.
	cleared map[string]bool
	// body is a replacement body, nil when the caller did not ask to change it.
	// It is a pointer so "replace the body with an empty one" stays distinct from
	// "leave the body alone" — the same distinction PatchFrontmatter makes for
	// absent versus empty frontmatter values.
	body *string
	// archived marks a document loaded from the archive folder. The archive-aware
	// index resolves archived ids on reads; until the write side moves a page back
	// before writing, a write to it is refused so it can never land in archive/.
	archived bool
}

// set records a frontmatter change. Reads keep going through frontmatter; the
// write path patches only the keys recorded here, so a phase transition does not
// re-render the keys it never touched.
func (d *document) set(key string, value any) {
	d.frontmatter[key] = value
	d.changed[key] = value
	delete(d.cleared, key)
}

// clear records a frontmatter key removal. Reads see the key as absent
// immediately, and persist strips its lines from the file. It is a separate verb
// from set because a removal is not a value: set(key, nil) renders `key: null`,
// which leaves the key present with an empty value.
func (d *document) clear(key string) {
	delete(d.frontmatter, key)
	delete(d.changed, key)
	if d.cleared == nil {
		d.cleared = map[string]bool{}
	}
	d.cleared[key] = true
}

// setBody records a replacement body. It is a separate verb from set because a
// body is not a frontmatter key: routing "body" through set would write a
// frontmatter field literally named body and leave the real body untouched.
func (d *document) setBody(body string) {
	d.body = &body
}

// withBody returns the document's raw bytes with the body replaced, keeping the
// frontmatter block byte-for-byte, and reports false when a replacement was
// requested but the file has no frontmatter block to anchor it to.
//
// The block is preserved rather than re-serialised on purpose: PatchFrontmatter
// patches only the keys in `changed`, and rebuilding the frontmatter through a
// serializer would re-render keys this handler never touched — the property
// persist's own comment exists to protect.
func (d document) withBody() ([]byte, bool) {
	if d.body == nil {
		return d.raw, true
	}
	head, ok := frontmatterBlock(d.raw)
	if !ok {
		// No parseable frontmatter block. Answering 200 here would be a silent
		// no-op: the caller asked to replace the body and nothing changed.
		return nil, false
	}
	return append(append([]byte{}, head...), []byte(*d.body)...), true
}

// frontmatterBlock returns the bytes up to and including the closing `---` line,
// newline included, so appending a body to them produces a well-formed file.
//
// The fence must sit at column 0. A `---` indented inside a YAML block scalar is
// part of a frontmatter VALUE, not the closing fence, and matching it would
// splice the new body into the middle of the frontmatter block.
func frontmatterBlock(raw []byte) ([]byte, bool) {
	const fence = "---"
	lines := bytes.SplitAfter(raw, []byte("\n"))
	if len(lines) == 0 || fenceLine(lines[0]) != fence {
		return nil, false
	}
	for i := 1; i < len(lines); i++ {
		if fenceLine(lines[i]) == fence {
			head := bytes.Join(lines[:i+1], nil)
			// A file whose closing fence is its last byte has no trailing newline;
			// appending a body to that would produce `---<body>` on one line and a
			// malformed document. The fence line always ends in a newline in the
			// output.
			if !bytes.HasSuffix(head, []byte("\n")) {
				head = append(head, '\n')
			}
			return head, true
		}
	}
	return nil, false
}

// fenceLine returns the line without its trailing newline, or "" when the line
// is indented — an indented `---` is content, never a fence.
func fenceLine(line []byte) string {
	trimmed := strings.TrimSuffix(string(line), "\n")
	trimmed = strings.TrimSuffix(trimmed, "\r")
	if trimmed != strings.TrimSpace(trimmed) {
		return ""
	}
	return trimmed
}

// loadDocument resolves the id through the index, reads the file, and parses its
// frontmatter. It writes the failure response itself and reports whether the
// caller should continue.
//
// vault names the vault the caller is writing to: empty means the primary vault,
// the only one this instance wrote to before multi-vault writes existed. A named
// vault is resolved inside that vault alone, never by falling back to the
// primary: an id the named vault does not hold is a 404 even when the primary
// holds the same id, because a write must not land in a vault the caller did not
// name.
func loadDocument(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	id string,
	vault string,
) (document, bool) {
	if !deps.isPrimaryVault(vault) {
		return loadAttachedWriteDocument(ctx, w, deps, id, vault)
	}
	item, found, invalid := deps.index.GetTask(id)
	if found {
		return readDocument(
			ctx, w, deps.store, deps.vaultPath, deps.tasksDir, deps.vault, deps.writer, item,
		)
	}
	if invalid != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_frontmatter",
			"reason": invalid,
			"path":   id,
		})
		return document{}, false
	}
	return archivedDocument(
		ctx, w, id, deps.index, deps.vaultPath, deps.vault, deps.writer,
	)
}

// loadAttachedWriteDocument resolves an id inside one named attached vault, for a
// write. It answers its own failures:
//
//   - 404 when this instance serves no such vault, or that vault holds no such
//     id — a vault name that does not resolve is never treated as the primary;
//   - 422 when the attached index knows the id only as invalid frontmatter;
//   - 503 when the vault is attached but this instance has no writer for it. That
//     is the git-rest deployment: one GIT_REST_URL addresses one repository, so an
//     attached vault's file has nowhere to go. Refusing is the only honest answer
//     — falling back to the primary's writer would commit the attached vault's
//     page into the primary's repository.
func loadAttachedWriteDocument(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	id string,
	vault string,
) (document, bool) {
	target, served := deps.index.VaultIndex(vault)
	if !served {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return document{}, false
	}
	cfg := target.Config()
	item, found, invalid := target.GetTask(id)
	if found {
		writer, ok := deps.writerFor(vault)
		if !ok {
			writeVaultWriteUnavailable(w, vault, item.Path)
			return document{}, false
		}
		return readDocument(
			ctx, w, deps.store, cfg.VaultPath, cfg.TasksDir, cfg.VaultName, writer, item,
		)
	}
	if invalid != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_frontmatter",
			"reason": invalid,
			"path":   id,
		})
		return document{}, false
	}
	entry, state, archived := target.LookupArchivedTask(id)
	if !archived || state != vaultapi.ArchiveReady {
		writeArchiveMiss(w, state)
		return document{}, false
	}
	if entry.Unreadable {
		return loadArchivedDocument(ctx, w, target, entry, cfg.VaultPath, cfg.VaultName, nil)
	}
	writer, ok := deps.writerFor(vault)
	if !ok {
		writeVaultWriteUnavailable(w, vault, entry.Path)
		return document{}, false
	}
	return loadArchivedDocument(
		ctx, w, target, entry, cfg.VaultPath, cfg.VaultName, writer,
	)
}

// writeVaultWriteUnavailable answers a write naming an attached vault this
// instance has no writer for.
func writeVaultWriteUnavailable(w http.ResponseWriter, vault, pagePath string) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error":  "vault_write_unavailable",
		"reason": "this instance has no writer for the named vault",
		"vault":  vault,
		"path":   pagePath,
	})
}

// loadReadDocument resolves a single-task read inside the vault the caller named.
// Unlike loadDocument it never requires a writer: a read must work on a read-only
// multi-vault instance (MULTI_VAULT=true, LOCAL_WRITE=false), which is the mode
// where a named read matters most. A named vault that is not the primary is
// resolved inside that vault alone, so a read is never answered by another
// vault's page holding the same id.
func loadReadDocument(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	id string,
	vault string,
) (document, bool) {
	if deps.isPrimaryVault(vault) {
		return loadDocument(ctx, w, deps, id, "")
	}
	target, served := deps.index.VaultIndex(vault)
	if !served {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return document{}, false
	}
	cfg := target.Config()
	item, found, invalid := target.GetTask(id)
	if found {
		return readDocument(
			ctx, w, deps.store, cfg.VaultPath, cfg.TasksDir, cfg.VaultName, nil, item,
		)
	}
	if invalid != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_frontmatter",
			"reason": invalid,
			"path":   id,
		})
		return document{}, false
	}
	return archivedDocument(
		ctx, w, id, target, cfg.VaultPath, cfg.VaultName, nil,
	)
}

// loadAttachedDocument serves the single-task read for a task that lives in an
// attached vault (multi-vault mode). It reports handled=false whenever the
// primary vault holds the id, knows it as invalid, or no attached vault holds it,
// so the caller falls through to loadDocument and its existing 404/422 answers.
//
// Without it a multi-vault list would return rows whose own detail read 404s, and
// the claude-wrapper flagged tick reads every listed task's detail: one 404 there
// fails the whole tick, for every vault.
//
// A read resolves by id alone and needs no writer: it reports the vault it found,
// and writer stays nil on the document because nothing writes through it.
func loadAttachedDocument(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	id string,
) (doc document, handled bool, ok bool) {
	if _, found, invalid := deps.index.GetTask(id); found || invalid != "" {
		return document{}, false, false
	}
	extras := deps.index.AttachedIndexes()
	// Same precedence as attachedLiveTask/attachedArchivedTask: a found row in
	// any attached vault wins over another vault's invalid or unreadable verdict,
	// so one broken copy never hides a valid task that shares its identifier.
	if item, cfg, invalid, found := findAttachedLive(extras, id); found {
		doc, ok = readDocument(
			ctx, w, deps.store, cfg.VaultPath, cfg.TasksDir, cfg.VaultName, nil, item,
		)
		return doc, true, ok
	} else if invalid != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_frontmatter",
			"reason": invalid,
			"path":   id,
		})
		return document{}, true, false
	}
	if _, found := deps.index.GetArchivedTask(id); found {
		// The primary vault's archive holds the id; let loadDocument serve it.
		return document{}, false, false
	}
	hit, unreadablePath, notReady, found := findAttachedArchived(extras, id)
	if found {
		cfg := hit.index.Config()
		doc, ok = loadArchivedDocument(
			ctx, w, hit.index, hit.entry, cfg.VaultPath, cfg.VaultName, nil,
		)
		return doc, true, ok
	}
	if unreadablePath != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_frontmatter",
			"reason": "unreadable frontmatter",
			"path":   unreadablePath,
		})
		return document{}, true, false
	}
	if notReady {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "archive_index_unavailable",
		})
		return document{}, true, false
	}
	return document{}, false, false
}

// findAttachedLive resolves id against the attached vaults' live rows, keeping
// the first invalid verdict so a caller sees it only when no vault holds a row.
func findAttachedLive(
	extras []*vaultapi.Index,
	id string,
) (vaultapi.TaskItem, vaultapi.Config, string, bool) {
	invalid := ""
	for _, extra := range extras {
		item, found, verdict := extra.GetTask(id)
		if found {
			return item, extra.Config(), "", true
		}
		if verdict != "" && invalid == "" {
			invalid = verdict
		}
	}
	return vaultapi.TaskItem{}, vaultapi.Config{}, invalid, false
}

// attachedArchiveHit is a readable archived entry in one attached vault.
type attachedArchiveHit struct {
	index *vaultapi.Index
	entry vaultapi.ArchiveEntry
}

// findAttachedArchived resolves id against the attached vaults' archive tables
// with the same precedence as findAttachedLive: a readable entry in any vault
// wins, while an unreadable entry's path and an unready archive are reported
// only when no readable entry was found.
func findAttachedArchived(
	extras []*vaultapi.Index,
	id string,
) (hit attachedArchiveHit, unreadablePath string, notReady bool, found bool) {
	for _, extra := range extras {
		entry, state, entryFound := extra.LookupArchivedTask(id)
		if state != vaultapi.ArchiveReady {
			notReady = true
			continue
		}
		if !entryFound {
			continue
		}
		if entry.Unreadable {
			if unreadablePath == "" {
				unreadablePath = entry.Path
			}
			continue
		}
		return attachedArchiveHit{index: extra, entry: entry}, "", false, true
	}
	return attachedArchiveHit{}, unreadablePath, notReady, false
}

// archivedDocument resolves id against one index's archive table after the live
// lookup missed. A miss answers 404 when the archive is ready and 503 while it is
// not, so a finished task is never silently reported as not found.
func archivedDocument(
	ctx context.Context,
	w http.ResponseWriter,
	id string,
	target *vaultapi.Index,
	vaultPath string,
	vault string,
	writer gitrest.Client,
) (document, bool) {
	entry, state, found := target.LookupArchivedTask(id)
	if !found || state != vaultapi.ArchiveReady {
		writeArchiveMiss(w, state)
		return document{}, false
	}
	return loadArchivedDocument(ctx, w, target, entry, vaultPath, vault, writer)
}

// writeArchiveMiss answers a lookup that missed the live rows and the archive
// table: 404 when the archive scan has succeeded, 503 while it has not, so an
// unscanned archive can never turn a finished task into a false not-found.
func writeArchiveMiss(w http.ResponseWriter, state vaultapi.ArchiveState) {
	if state == vaultapi.ArchiveReady {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "archive_index_unavailable",
	})
}

// loadArchivedDocument builds the same document shape a live page returns for
// an archived page, reading the page through the index's single source-aware
// reader. A working-tree-sourced entry is tagged with the working-tree stat for
// cache validation; a commit-sourced entry carries no working-tree path, so a
// dirty checkout can never tag it.
func loadArchivedDocument(
	ctx context.Context,
	w http.ResponseWriter,
	index *vaultapi.Index,
	entry vaultapi.ArchiveEntry,
	vaultPath string,
	vault string,
	writer gitrest.Client,
) (document, bool) {
	absPath := ""
	var absStat documentPageStat
	if entry.SourceHead == "" {
		absPath = workingTreeDocumentAbsPath(vaultPath, entry.Path)
		absStat = statDocumentPage(absPath)
	}
	page, item, ok := resolveArchivedTaskItem(ctx, w, index, entry)
	if !ok {
		return document{}, false
	}
	return document{
		item:        item,
		raw:         []byte(page.Content),
		frontmatter: maps.Clone(page.RawMap()),
		changed:     map[string]any{},
		vault:       vault,
		writer:      writer,
		absPath:     absPath,
		absStat:     absStat,
		archived:    true,
	}, true
}

// refuseArchivedWrite answers a write to a task page that still lives in the
// archive folder. The archive-aware index resolves archived ids on reads; the
// write side that moves a page back before writing replaces this refusal, so a
// write can never land in archive/.
func refuseArchivedWrite(w http.ResponseWriter, d document) bool {
	if !d.archived {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]string{
		"error":  "archive_task_read_only",
		"reason": "the task page lives in the archive folder and this build cannot move it back",
		"path":   d.item.Path,
	})
	return true
}

// resolveArchivedTaskItem reads one archived page through the index's
// ArchivedPage (the single reader, honouring the entry's source commit) and
// projects it through ArchivedTaskItem. An unreadable entry answers 422 naming
// the archived path; a read or parse failure answers 500 read_failed naming the
// archived path with a fixed reason (the detail is logged, never echoed), never
// 404.
func resolveArchivedTaskItem(
	ctx context.Context,
	w http.ResponseWriter,
	index *vaultapi.Index,
	entry vaultapi.ArchiveEntry,
) (*domain.Page, vaultapi.TaskItem, bool) {
	if entry.Unreadable {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_frontmatter",
			"reason": "unreadable frontmatter",
			"path":   entry.Path,
		})
		return nil, vaultapi.TaskItem{}, false
	}
	page, err := index.ArchivedPage(ctx, entry)
	if err != nil {
		glog.Warningf("archived page %s read failed: %v", entry.Path, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "read_failed",
			"reason": "the archived page could not be read",
			"path":   entry.Path,
		})
		return nil, vaultapi.TaskItem{}, false
	}
	item, reason, ok := index.ArchivedTaskItem(ctx, page)
	if !ok {
		glog.Warningf("archived page %s projection failed: %s", entry.Path, reason)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "read_failed",
			"reason": "the archived page could not be read",
			"path":   entry.Path,
		})
		return nil, vaultapi.TaskItem{}, false
	}
	vaultapi.ApplyArchiveEntryFields(&item, entry)
	return page, item, true
}

// readDocument reads one indexed task's page from the given vault tree and parses
// its frontmatter, answering the error itself when either step fails. The vault
// it read from is recorded on the document, so the write that follows lands where
// the page lives.
func readDocument(
	ctx context.Context,
	w http.ResponseWriter,
	store storage.PageStorage,
	vaultPath string,
	tasksDir string,
	vault string,
	writer gitrest.Client,
	item vaultapi.TaskItem,
) (document, bool) {
	// The read goes through the page storage rather than the filesystem, so it
	// increments vault_api_file_reads_total{kind="page_read"}. That counter is the
	// positive control a verification run discriminates on: a handler that read
	// the file directly would leave the criterion nothing to observe.
	//
	// The stat is taken BEFORE the read: if the page changes in between, the
	// cache entry is tagged with the older stat and the next read misses.
	absPath := workingTreeDocumentAbsPath(vaultPath, item.Path)
	absStat := statDocumentPage(absPath)
	pagesDir := tasksDir
	if item.Path != "" {
		if dir := path.Dir(item.Path); dir != "." && dir != "/" {
			pagesDir = dir
		}
	}
	page, err := store.ReadPage(ctx, vaultPath, pagesDir, item.Title)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "read_failed",
			"reason": err.Error(),
			"path":   item.Path,
		})
		return document{}, false
	}
	raw := []byte(page.Content)
	// ReadPage already parsed the frontmatter block; parsing the same bytes a
	// second time (storage.ParseFrontmatterMap) doubled the YAML cost of every
	// document read. Clone the parsed map because the write paths mutate
	// document.frontmatter in place.
	frontmatter := maps.Clone(page.RawMap())
	return document{
		item:        item,
		raw:         raw,
		frontmatter: frontmatter,
		changed:     map[string]any{},
		vault:       vault,
		writer:      writer,
		absPath:     absPath,
		absStat:     absStat,
	}, true
}

// phase returns the task's current phase, normalized. An absent or unparseable
// phase reads as empty, which every graph treats as not past todo.
func (d document) phase() domain.TaskPhase {
	raw, ok := d.frontmatter["phase"].(string)
	if !ok {
		return ""
	}
	normalized, ok := domain.NormalizeTaskPhase(raw)
	if !ok {
		return ""
	}
	return normalized
}

// status returns the task's current status, normalized.
func (d document) status() domain.TaskStatus {
	raw, ok := d.frontmatter["status"].(string)
	if !ok {
		return ""
	}
	normalized, ok := domain.NormalizeTaskStatus(raw)
	if !ok {
		return ""
	}
	return normalized
}

// write patches the changed frontmatter keys into the original bytes, hands the
// whole file to git-rest, and answers with the values the caller asked for.
func (d document) write(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	status, phase string,
) {
	if !d.persist(ctx, w, deps) {
		return
	}
	writeJSON(w, http.StatusOK, writeResponse{
		ID:     d.item.ID,
		Path:   d.item.Path,
		Status: status,
		Phase:  phase,
	})
}

// persist renders the changed keys into the original bytes, hands the file to
// git-rest and publishes the change event. It answers its own failures and
// reports whether the caller should go on to write a response.
//
// Both the write and the event take the vault the document was loaded from, so a
// page held by an attached vault is committed to that vault's tree and its event
// carries that vault's name.
func (d *document) persist(ctx context.Context, w http.ResponseWriter, deps writeDeps) bool {
	if d.writer == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "vault_write_unavailable",
			"reason": "this document was loaded for reading and has no writer",
			"vault":  d.vault,
			"path":   d.item.Path,
		})
		return false
	}
	if refuseArchivedWrite(w, *d) {
		return false
	}
	content, bodyOK := d.withBody()
	if !bodyOK {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_document",
			"reason": "no frontmatter block to anchor a replacement body to",
			"path":   d.item.Path,
		})
		return false
	}
	rendered, err := storage.PatchFrontmatter(ctx, d.changed, string(content))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "render_failed",
			"reason": err.Error(),
			"path":   d.item.Path,
		})
		return false
	}
	if len(d.cleared) > 0 {
		renderedBytes, err := removeFrontmatterKeys(ctx, []byte(rendered), clearedKeys(d.cleared))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error":  "render_failed",
				"reason": err.Error(),
				"path":   d.item.Path,
			})
			return false
		}
		rendered = string(renderedBytes)
	}
	if err := d.writer.WriteFile(ctx, d.item.Path, []byte(rendered)); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error":  "git_rest_failed",
			"reason": err.Error(),
			"path":   d.item.Path,
		})
		return false
	}
	// The bytes just written are the document's new truth: the response view and
	// the change event both read raw, so leaving the pre-write copy here would
	// answer a body PATCH with the body it replaced.
	d.raw = []byte(rendered)
	evictDocument(deps, *d)
	// The file has landed in git, so the response is already decided: a publish
	// failure must not turn a write that happened into an error the client retries,
	// because that retry would be refused as an already-applied transition.
	//
	// The event is therefore best-effort here, but a failure is not silent: the pull
	// path diffs the commit this write produced and publishes the same change, so a
	// broker outage or a timeout delays the event rather than dropping it. Publishing
	// under WithoutCancel keeps a client hanging up from being one of those causes —
	// only the timeout can end it.
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	err = deps.publisher.PublishChanged(publishCtx, d.task(d.vault))
	cancel()
	if err != nil {
		// ErrNotReady is the startup window, not a fault: the producer is still being
		// built. It is still a lost event — nothing retries it — but logging it at
		// Error would put an unbounded ERROR stream on every write for the whole of a
		// broker outage, which is the noise the discard publisher exists to avoid for
		// the disabled case.
		if errors.Is(err, publisher.ErrNotReady) {
			glog.Warningf(
				"task publisher not ready, change event for %s is lost: %v",
				d.item.Path,
				err,
			)
		} else {
			glog.Errorf(
				"publish change event for task %s failed and the event is lost: %v",
				d.item.Path,
				err,
			)
		}
	}
	return true
}

// task renders the document as a change-event payload. The identifier is the
// index's id, which is the task's own task_identifier and falls back to a
// filename slug only when the file carries none — the same value GET
// /api/v1/tasks serves, so a consumer keys on one id across both paths.
func (d document) task(vault string) lib.Task {
	return lib.Task{
		TaskIdentifier: lib.TaskIdentifier(d.item.ID),
		Vault:          vault,
		Frontmatter:    lib.TaskFrontmatter(d.frontmatter),
		Content:        lib.TaskContent(pageBody(string(d.raw))),
	}
}

// frontmatterEnd returns the offset just past the frontmatter block's closing
// delimiter, or -1 when the content carries no parseable block.
//
// The delimiter is a line that is exactly "---". Matching a bare "\n---" prefix
// instead would also match a block scalar whose first line begins with dashes —
// YAML permits one — and then cut the real frontmatter in half, moving the rest
// of it into the body. That is the one way the read and the body write can
// silently corrupt a task.
func frontmatterEnd(raw string) int {
	lines := strings.SplitAfter(raw, "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r\n") != "---" {
		return -1
	}
	offset := len(lines[0])
	for _, line := range lines[1:] {
		offset += len(line)
		if strings.TrimRight(line, "\r\n") == "---" {
			return offset
		}
	}
	return -1
}

// pageBody returns the markdown body after the frontmatter's closing delimiter.
// A write re-renders only the frontmatter, so the body is taken from the bytes on
// disk rather than from the rendered string.
func pageBody(raw string) string {
	end := frontmatterEnd(raw)
	if end < 0 {
		return ""
	}
	// Both line endings, because a vault checked out on a machine with autocrlf can
	// carry CRLF and the event body must not start with a stray \r.
	return strings.TrimPrefix(strings.TrimPrefix(raw[end:], "\r"), "\n")
}

// decodeBody reads a JSON body capped at the write endpoints' limit, answering
// 400 when it is not one.
func decodeBody(
	w http.ResponseWriter,
	r *http.Request,
	target any,
) bool {
	return decodeBodyLimited(w, r, target, maxWriteBodyBytes)
}

// decodeBodyLimited reads a JSON body capped at limit bytes. The merge endpoint
// carries three complete file contents, so it cannot share the write endpoints'
// cap, which was chosen for a phase name, a status name and an approver.
func decodeBodyLimited(
	w http.ResponseWriter,
	r *http.Request,
	target any,
	limit int64,
) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := decoder.Decode(target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_body",
			"reason": err.Error(),
		})
		return false
	}
	return true
}

// refusalStatus maps a refusal code to the status the caller should see.
//
// The split for the answer codes follows the frontmatter guards: a value the
// domain does not accept (an index that names no question, a repeated index) is
// a well-formed request the server cannot satisfy — 422 — while an answer whose
// own content the format cannot carry is a malformed field — 400, the same
// status the PATCH route gives a body it cannot decode.
func refusalStatus(code string) int {
	switch code {
	case rules.CodeApprovalIsAVerb, rules.CodeBlankApprover,
		rules.CodeUnrecordableAnswer:
		return http.StatusBadRequest
	case rules.CodeUnknownPhase, rules.CodeUnknownStatus,
		rules.CodeUnknownOpenQuestion, rules.CodeDuplicateAnswer:
		return http.StatusUnprocessableEntity
	case rules.CodeInvalidClock:
		return http.StatusInternalServerError
	}
	return http.StatusConflict
}

// writeRefusalError renders a *rules.RefusalError as the endpoint's error body. A refusal
// that is not one of this package's typed errors is reported as a bad request
// rather than silently answered 200.
func writeRefusalError(w http.ResponseWriter, err error, path string) {
	var refusal *rules.RefusalError
	if !errors.As(err, &refusal) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "refused",
			"reason": err.Error(),
			"path":   path,
		})
		return
	}
	body := map[string]any{
		"error":  refusal.Code,
		"reason": refusal.Detail,
		"path":   path,
	}
	if refusal.From != "" {
		body["from"] = refusal.From
	}
	if refusal.To != "" {
		body["to"] = refusal.To
	}
	if len(refusal.Allowed) > 0 {
		body["allowed"] = refusal.Allowed
	}
	writeJSON(w, refusalStatus(refusal.Code), body)
}
