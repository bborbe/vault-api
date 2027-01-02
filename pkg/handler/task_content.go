// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	lib "github.com/bborbe/agent"
	"github.com/bborbe/vault/pkg/domain"
	"github.com/bborbe/vault/pkg/storage"
	"github.com/google/uuid"
	"github.com/gorilla/mux"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/rules"
)

// TaskDocument is one task read in full: the identifier the index resolves, the
// title, the whole frontmatter block and the markdown body. The listing serves
// the flat projection; this serves the page, which is what a caller that needs
// to read or rewrite a task's content actually wants.
type TaskDocument struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Path is the vault-relative path the page was read from or written to. It
	// is the live path after a move-back from the archive folder.
	Path        string         `json:"path,omitempty"`
	Frontmatter map[string]any `json:"frontmatter"`
	Body        string         `json:"body"`
	// WikilinkTargets is every `[[target]]` name the frontmatter values carry,
	// deduplicated. A caller that treats any frontmatter wikilink as a link
	// reads them here instead of rendering the untyped frontmatter map itself.
	WikilinkTargets []string `json:"wikilink_targets"`
	// Reopened marks a create that replaced a terminal occupant rather than
	// writing a free path. Absent on every ordinary create, so a caller that
	// ignores it is unaffected and one that logs it can record the reopen.
	Reopened bool `json:"reopened,omitempty"`
}

// contentRequest is the body of PUT /api/v1/tasks/{id}/content. It carries the
// markdown body only: the caller names a task, never a path, and the frontmatter
// is not its to replace through this route.
// Body is a pointer so a request that omits it is refused. With a plain string a
// caller that sent the wrong field name — `frontmatter`, say — would decode to an
// empty body and blank the task's content, which is the one destructive outcome
// this route can have.
type contentRequest struct {
	Body *string `json:"body"`
}

// createRequest is the body of POST /api/v1/tasks. The caller supplies the
// title; the server owns the filename, the directory and the serialisation.
//
// Reopen is opt-in and names the only case it covers: "terminal". Absent or any
// other value keeps the route's original behaviour, where any occupant is a
// conflict, so no existing caller changes. See reopenTerminal.
type createRequest struct {
	Title       string         `json:"title"`
	Frontmatter map[string]any `json:"frontmatter"`
	Body        string         `json:"body"`
	Reopen      string         `json:"reopen,omitempty"`
}

// reopenTerminal is the only accepted value of createRequest.Reopen: replace a
// task whose status is terminal, and refuse every other occupant.
const reopenTerminal = "terminal"

// typedTaskFields is the subset of frontmatter this API validates and reasons
// about — the keys whose values it checks against a transition graph, a
// normalised vocabulary or a rule. It is not the whole of what a write may name:
// the agent pipeline's own keys are accepted too, through agentPipelineFields
// below, and the two are kept apart deliberately (see that map's comment).
//
// The set is not written down here. This API and agent-task-controller both
// import github.com/bborbe/agent, which owns the one definition — TaskTypedFields,
// TaskPipelineFields, TaskPatchFields and the TaskPatchFieldAdmitted predicate.
// A copy per repository is what let the two drift: the controller's denylist fell
// one field behind the schema, so a result carrying run_claim was refused whole,
// retried three times, acked, and dropped — measured 2026-11-20 19:52 on
// agent-task-controller-personal-0.
//
// It is an allowlist rather than a denylist because the alternative — accept
// anything the caller sends — lets a client write keys this API does not model
// and cannot validate, which is the drift the typed surface exists to stop.
// Approval is deliberately absent: approved_by and approved_at are written by
// the approve endpoint alone.
var typedTaskFields = lib.TaskTypedFields()

// agentPipelineFields is the frontmatter the agent pipeline writes through this
// API. It is a separate set from typedTaskFields on purpose: a key in
// typedTaskFields is one this API validates and reasons about (status, phase,
// assignee), while a key here is one it stores and carries without interpreting
// it. Merging the two would hide that difference from the next reader and would
// invite treating trigger_count as though this API knew what it counts.
//
// Like typedTaskFields it is imported rather than copied: the pipeline owns this
// key list in another repository, so a copy here would be one release behind the
// producer. The incident history that grew the list — a spawn losing current_job
// to an unknown last_result_status, the watchers' create keys, the metrics
// namespace refused 240 times in 24 h — is recorded in the agent repo beside the
// definition.
//
// max_retries is the one key this API did not already accept: it rides a result
// PATCH as an operator-set value, and refusing it refused the whole
// read-modify-write.
var agentPipelineFields = lib.TaskPipelineFields()

// unionFields returns a fresh map holding every key of the given sets.
func unionFields(sets ...map[string]bool) map[string]bool {
	fields := map[string]bool{}
	for _, set := range sets {
		for key := range set {
			fields[key] = true
		}
	}
	return fields
}

// view renders the document as the typed read.
func (d document) view() TaskDocument {
	return TaskDocument{
		ID:              d.item.ID,
		Title:           d.item.Title,
		Path:            d.item.Path,
		Frontmatter:     d.frontmatter,
		Body:            pageBody(string(d.raw)),
		WikilinkTargets: frontmatterWikilinkTargets(d.frontmatter),
	}
}

// handleGetTaskDocument serves GET /api/v1/tasks/{id}.
//
// ?ref=<ref> serves the same document read from the committed history instead of
// the working tree. The two views differ for up to one git-rest commit window:
// a write is in the working tree the moment vault-api accepts it, while the
// commit that carries it lands on git-rest's cadence. A caller verifying that a
// write landed must ask for the committed view, because the working-tree view
// already reports a write that has not been committed at all.
func handleGetTaskDocument(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := mux.Vars(r)["id"]
		vault := vaultParam(r)
		if ref := strings.TrimSpace(r.URL.Query().Get("ref")); ref != "" {
			serveCommittedDocument(w, r, deps, id, vault, ref)
			return
		}
		serveWorkingTreeDocument(w, r, deps, id, vault)
	}
}

// serveCommittedDocument answers a ?ref= read from the primary vault's committed
// history. A committed read of an attached vault is refused rather than answered
// from the wrong history: that history holds no other vault's commits.
func serveCommittedDocument(
	w http.ResponseWriter,
	r *http.Request,
	deps writeDeps,
	id string,
	vault string,
	ref string,
) {
	if !deps.isPrimaryVault(vault) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "ref_vault_unsupported",
			"reason": "a committed read serves the primary vault only",
			"vault":  vault,
		})
		return
	}
	document, ok := loadCommittedDocument(r.Context(), w, deps, id, ref)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, document.view())
}

// serveWorkingTreeDocument answers the working-tree read. A named vault is
// resolved there and only there — an id it does not hold is a 404 even when the
// primary holds it, so a read can never be answered by the wrong vault's page. An
// unnamed read keeps the pre-multi-vault behaviour: the primary vault wins, then
// any attached vault holding the id.
func serveWorkingTreeDocument(
	w http.ResponseWriter,
	r *http.Request,
	deps writeDeps,
	id string,
	vault string,
) {
	if body, ok := cachedWorkingTreeDocument(deps, id, vault); ok {
		writeCachedDocument(w, body)
		return
	}
	if vault != "" {
		document, ok := loadReadDocument(r.Context(), w, deps, id, vault)
		if !ok {
			return
		}
		writeWorkingTreeDocument(w, deps, document)
		return
	}
	if document, handled, ok := loadAttachedDocument(r.Context(), w, deps, id); handled {
		if ok {
			writeWorkingTreeDocument(w, deps, document)
		}
		return
	}
	document, ok := loadDocument(r.Context(), w, deps, id, "")
	if !ok {
		return
	}
	writeWorkingTreeDocument(w, deps, document)
}

// loadCommittedDocument resolves the id through the index and reads the page as
// it exists at ref, rather than as the working tree currently holds it.
//
// The index still supplies the path: a record that has never been committed has
// no path at the ref either, and answering from the index is what keeps the
// route's identifier addressing identical on both views.
//
// ⚠️ ID and Title are the working-tree projection, not the committed ones. In the
// window this route exists to serve — a working-tree write that has not committed
// — a re-addressed or renamed task therefore reports the working-tree ID/Title
// alongside the committed frontmatter and body. Callers comparing ID against
// frontmatter.task_identifier must treat a mismatch as that window, not as
// corruption.
func loadCommittedDocument(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	id string,
	ref string,
) (document, bool) {
	item, found, invalid := deps.index.GetTask(id)
	if found {
		return committedDocument(ctx, w, deps, item, ref)
	}
	if invalid != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_frontmatter",
			"reason": invalid,
			"path":   id,
		})
		return document{}, false
	}
	entry, state, archived := deps.index.LookupArchivedTask(id)
	if !archived || state != vaultapi.ArchiveReady {
		writeArchiveMiss(w, state)
		return document{}, false
	}
	// A committed read must read only at ref: build the item from the archive
	// entry (path, title, id, status) and let committedDocument read the bytes
	// at ref, so a missing or unparseable working-tree copy cannot fail a read
	// whose ref holds the page.
	archivedItem := vaultapi.TaskItem{}
	vaultapi.ApplyArchiveEntryFields(&archivedItem, entry)
	return committedDocument(ctx, w, deps, archivedItem, ref)
}

// committedDocument reads the indexed item's page at ref and parses its
// frontmatter, answering the differ and parse failures itself.
func committedDocument(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	item vaultapi.TaskItem,
	ref string,
) (document, bool) {
	raw, err := deps.differ.ReadAt(ctx, ref, item.Path)
	if err != nil {
		// A path absent from a ref that does resolve is the ordinary
		// not-committed-yet state, and 404 is what lets the caller treat it as
		// "not landed" rather than as a broken read.
		if errors.Is(err, vaultapi.ErrNotAtRef) {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error":  "not_found",
				"reason": "not present at ref " + ref,
				"path":   item.Path,
			})
			return document{}, false
		}
		if errors.Is(err, vaultapi.ErrInvalidRef) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid_ref",
			})
			return document{}, false
		}
		// A fixed reason: the underlying error carries git's argv and stderr,
		// which would echo the vault's on-disk paths back to the caller. The
		// detail is logged by the differ.
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "read_failed",
		})
		return document{}, false
	}
	frontmatter, err := storage.ParseFrontmatterMap(ctx, raw)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_frontmatter",
			"reason": err.Error(),
			"path":   item.Path,
		})
		return document{}, false
	}
	return document{
		item:        item,
		raw:         raw,
		frontmatter: frontmatter,
		changed:     map[string]any{},
	}, true
}

// handlePatchTask serves PATCH /api/v1/tasks/{id}: a typed partial update of the
// frontmatter. Status and phase go through the same transition graph the
// dedicated endpoints use, so a PATCH cannot reach a state those refuse.
//
// The request may carry a whole document body under "body" (see below), so this
// route reads under maxTaskBodyBytes rather than the 64 KiB write-endpoint cap.
// Under the small cap a ~130 KB result publish was refused with
// `400 invalid_body: http: request body too large`; the task never gained its
// `## Result`, stayed non-terminal, and was re-dispatched until its trigger cap
// parked it — so a release job that had actually run looked like three silent
// failures.
func handlePatchTask(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request map[string]any
		if !decodeBodyLimited(w, r, &request, maxTaskBodyBytes) {
			return
		}
		document, ok := loadDocument(ctx, w, deps, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		if code := patchFieldRefusal(w, request, document); code != "" {
			return
		}
		if !patchTransitions(w, request, document) {
			return
		}
		if !applyPatchGuards(w, request, &document, deps.clock.Now().Time()) {
			return
		}
		// "body" is the one key that is not frontmatter: it replaces the file's
		// body in the same commit as the field changes, so a caller that must move
		// frontmatter and body together (the controller's planning retry appends a
		// bullet and bumps a counter) does not have to make two writes and lose the
		// atomicity between them.
		if raw, ok := request["body"]; ok {
			body, isString := raw.(string)
			if !isString {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error":  "invalid_body",
					"reason": "body must be a string",
				})
				return
			}
			document.setBody(body)
			delete(request, "body")
		}
		for key, value := range request {
			document.set(key, value)
		}
		if !document.persist(ctx, w, deps) {
			return
		}
		writeJSON(w, http.StatusOK, document.view())
	}
}

// readdressRetry answers a readdress whose target the task already carries. With
// no previous there is nothing to write; otherwise previous is recorded alone.
func readdressRetry(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	document *document,
	previous string,
) {
	if previous == "" {
		writeJSON(w, http.StatusOK, document.view())
		return
	}
	document.set("task_identifier_previous", previous)
	if !document.persist(ctx, w, deps) {
		return
	}
	writeJSON(w, http.StatusOK, document.view())
}

// readdressRequest is the body of POST /api/v1/tasks/{id}/readdress.
//
// Previous is optional and additive: a request that omits it behaves exactly as
// this route always has. When supplied it is recorded as the file's
// task_identifier_previous in the SAME write as the new identifier, so a result
// already in flight under the replaced address still resolves to this file. The
// scanner's identifier repair needs that pairing — writing the two in separate
// requests would leave a window where neither address resolves.
type readdressRequest struct {
	TaskIdentifier string `json:"task_identifier"`
	Previous       string `json:"previous,omitempty"`
}

// handleReaddressTask serves POST /api/v1/tasks/{id}/readdress: the task's
// task_identifier changes and the file does not move.
//
// It exists because PATCH refuses task_identifier by design — *"only a create may
// name it: a PATCH that changed it would break the addressing the API rests on"*
// — and the controller's planning-retry mints a new identifier on every retry,
// because a retry is a fresh attempt rather than a continuation. That intent is
// legitimate, so it gets its own verb: one auditable operation that says "this
// task is now addressed differently", instead of smuggling the change through an
// ordinary field write.
//
// ⚠️ The cost is real and is not hidden: the old identifier stops resolving for
// every caller holding it. The refusal when the target identifier is already
// taken is therefore mandatory, not defensive — silently merging two tasks into
// one address is the worst outcome available here.
func handleReaddressTask(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request readdressRequest
		if !decodeBody(w, r, &request) {
			return
		}
		next := strings.TrimSpace(request.TaskIdentifier)
		if next == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid_task_identifier",
			})
			return
		}
		previous := strings.TrimSpace(request.Previous)
		// A "previous" equal to the new address records nothing: it would tell a
		// later resolver that the task used to answer to the name it now carries.
		if previous == next {
			previous = ""
		}
		document, ok := loadDocument(ctx, w, deps, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		if document.item.ID == next {
			// Already addressed that way: a retry of the same move is a no-op, not
			// a collision with itself. Answering 409 here would make the verb
			// non-idempotent for a caller that re-sends it.
			//
			// `previous` is still applied, because a caller re-sending the whole
			// move must not lose the in-flight identity just because the
			// identifier half already landed. With no previous there is nothing
			// to write, so the no-op stays a no-op.
			readdressRetry(ctx, w, deps, &document, previous)
			return
		}
		if readdressRefused(w, deps, document, next) {
			return
		}
		document.set("task_identifier", next)
		// Recorded in the same patch as the identifier, so the move and the
		// in-flight address are one commit rather than two.
		if previous != "" {
			document.set("task_identifier_previous", previous)
		}
		// Set before persist, not after: persist publishes the change event, and
		// that event's TaskIdentifier is read from the item. Assigning afterwards
		// emits a re-address announcement carrying the OLD address, which is the
		// one value a caller must not be told after the move.
		document.item.ID = next
		if !document.persist(ctx, w, deps) {
			return
		}
		writeJSON(w, http.StatusOK, document.view())
	}
}

// readdressOccupant resolves the live page that already answers to a re-address
// target, inside the vault the task being moved belongs to. A primary-only lookup
// would miss a collision in an attached vault — and would report a collision with
// a primary page that the move never touches. Live rows only: an archived
// occupant is answered by readdressArchivedOccupant for every vault, so the
// attached vault returns the same archived-occupant payload as the primary.
func readdressOccupant(
	deps writeDeps,
	doc document,
	next string,
) (vaultapi.TaskItem, bool) {
	target := deps.index
	if !deps.isPrimaryVault(doc.vault) {
		index, ok := deps.index.VaultIndex(doc.vault)
		if !ok {
			return vaultapi.TaskItem{}, false
		}
		target = index
	}
	item, found, _ := target.GetTask(next)
	return item, found
}

// readdressRefused answers the request when the new identifier may not be
// written: the archive has not been scanned (503, the shared identifier-write
// guard), a different live page already answers to the target (409), or an
// archived page holds it (409). It reports whether the caller must stop.
func readdressRefused(
	w http.ResponseWriter,
	deps writeDeps,
	document document,
	next string,
) bool {
	if !archiveReadyForVault(w, deps, document.vault) {
		return true
	}
	if occupant, found := readdressOccupant(deps, document, next); found &&
		occupant.Path != document.item.Path {
		// A different page already answers to the target. The Path comparison
		// is what separates that from the task's own title or slug resolving
		// back to itself — GetTask keys identifier, name and slug in one map,
		// so re-addressing to one's own title lands here otherwise and would
		// answer 409 naming the task itself.
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":           "task_exists",
			"id":              occupant.Title,
			"task_identifier": occupant.ID,
			"status":          occupant.Status,
		})
		return true
	}
	entry, state, archived := readdressArchivedOccupant(deps, document, next)
	if state != vaultapi.ArchiveReady {
		writeArchiveMiss(w, state)
		return true
	}
	if archived {
		// An archived page already holds the target identifier; minting it on
		// a live page would leave two pages sharing one identifier, the live
		// row shadowing the archived one.
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "task_exists",
			"id":    next,
			"path":  entry.Path,
		})
		return true
	}
	return false
}

// readdressArchivedOccupant reports an archived page that already holds the
// target identifier, inside the vault the task being moved belongs to.
func readdressArchivedOccupant(
	deps writeDeps,
	doc document,
	next string,
) (vaultapi.ArchiveEntry, vaultapi.ArchiveState, bool) {
	if deps.isPrimaryVault(doc.vault) {
		return deps.index.LookupArchivedTask(next)
	}
	target, ok := deps.index.VaultIndex(doc.vault)
	if !ok {
		return vaultapi.ArchiveEntry{}, vaultapi.ArchiveNotLoaded, false
	}
	return target.LookupArchivedTask(next)
}

// The metrics_ namespace is not defined here either. lib.TaskPatchFieldAdmitted
// is the whole rule — the two enumerated sets plus the metrics_ prefix that
// admits the strategy-prototype agent's run-record keys without an API release
// (measured 2026-11-18 on dev: six metrics_ keys refused, 240 attempts in 24 h,
// every one a successful run that could not write its page). Importing it is
// what keeps this API and the task controller from disagreeing about which keys
// a write may name.

// fieldRefusal answers the request itself when a named field may not be written
// through this route, and returns "" when every field is allowed. Both write
// routes go through it, so a key one of them refuses cannot be written through
// the other — the asymmetry that made a create a way around the PATCH allowlist.
func fieldRefusal(
	w http.ResponseWriter,
	fields map[string]any,
	allowed map[string]bool,
	path string,
) string {
	for key := range fields {
		if key == "approved_by" || key == "approved_at" {
			writeRefusalError(w, rules.RefuseApprovalRecordWrite(), path)
			return "approval"
		}
		if !allowed[key] && !lib.TaskPatchFieldAdmitted(key) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "unknown_field",
				"field": key,
				"path":  path,
			})
			return "unknown"
		}
	}
	return ""
}

// patchFields is the frontmatter a PATCH may name: the typed surface plus the
// keys the agent pipeline owns, unioned once at init. The call site below is
// handed this flat map, not the two sets — the typed/pipeline distinction lives
// at the two declarations above, not at the refusal.
var patchFields = unionFields(
	typedTaskFields,
	agentPipelineFields,
	map[string]bool{
		"claude_session_started": true,
		// flag_set_by admits the flagged-tick provenance key. The shared
		// bborbe/agent allowlist does not carry it, so a create from a
		// recurring Schedule that stamps `flag: true` + `flag_set_by: operator`
		// was refused whole with `400 unknown_field field=flag_set_by` and its
		// row never materialized. Measured 2026-12-14 on
		// agent-task-controller-personal-0: the morning-preparation create was
		// declined by the other three controllers as cross-vault, the owning
		// controller logged nothing (its failure line passes a 10 s rate
		// sampler), and no `Morning Preparation - 2026-12-14` file appeared
		// while every sibling Schedule's did. Same class as `created` (v0.34.1)
		// and `claude_session_id` (v0.22.7).
		"flag_set_by": true,
	},
)

// patchFieldRefusal answers the request itself when a named field may not be
// written through PATCH, and returns "" when every field is allowed.
// patchBodyKey is the one request key on PATCH that is not a frontmatter field:
// it replaces the file's body, in the same commit as the field changes.
const patchBodyKey = "body"

// patchAcceptedFields is the PATCH allowlist plus the body key. It is separate
// from patchFields so the body never becomes a writable FRONTMATTER field — the
// create route and every other consumer keep seeing the fields-only list.
var patchAcceptedFields = unionFields(patchFields, map[string]bool{patchBodyKey: true})

func patchFieldRefusal(w http.ResponseWriter, request map[string]any, doc document) string {
	if !guardTDRDecisionFields(w, request, doc) {
		return "tdr"
	}
	return fieldRefusal(w, request, patchAcceptedFields, doc.item.Path)
}

// createFields is the PATCH allowlist plus task_identifier, which only a create
// may name: a PATCH that changed it would break the addressing the API rests on.
var createFields = unionFields(patchFields, map[string]bool{"task_identifier": true})

// createValues normalises the status and phase a create carries. It deliberately
// does NOT run the transition graph — a create is not a transition — but it does
// refuse an unknown value, because the index excludes a task whose status or
// phase does not parse: such a task answers 201 and then never appears in any
// listing, which is the silent-wrongness this surface exists to remove.
func createValues(w http.ResponseWriter, fields map[string]any, path string) bool {
	if raw, present := fields["status"]; present {
		target, ok := domain.NormalizeTaskStatus(fmt.Sprint(raw))
		if !ok {
			writeRefusalError(w, rules.UnknownStatus(fmt.Sprint(raw)), path)
			return false
		}
		fields["status"] = string(target)
	}
	if raw, present := fields["phase"]; present {
		target, ok := domain.NormalizeTaskPhase(fmt.Sprint(raw))
		if !ok {
			writeRefusalError(w, rules.UnknownPhase(fmt.Sprint(raw)), path)
			return false
		}
		fields["phase"] = string(target)
	}
	return true
}

// patchTransitions validates the status and phase a PATCH carries against the
// transition graph, answering the request itself on a refusal. It reports
// whether the caller should go on to write.
func patchTransitions(w http.ResponseWriter, request map[string]any, document document) bool {
	if raw, present := request["status"]; present {
		target, ok := domain.NormalizeTaskStatus(fmt.Sprint(raw))
		if !ok {
			writeRefusalError(w, rules.UnknownStatus(fmt.Sprint(raw)), document.item.Path)
			return false
		}
		if err := rules.ValidateStatusTransition(
			document.phase(), document.status(), target,
		); err != nil {
			writeRefusalError(w, err, document.item.Path)
			return false
		}
		request["status"] = string(target)
	}
	if raw, present := request["phase"]; present {
		target, ok := domain.NormalizeTaskPhase(fmt.Sprint(raw))
		if !ok {
			writeRefusalError(w, rules.UnknownPhase(fmt.Sprint(raw)), document.item.Path)
			return false
		}
		if err := rules.ValidateTaskPhaseTransition(
			document.phase(), document.status(), target,
		); err != nil {
			writeRefusalError(w, err, document.item.Path)
			return false
		}
		request["phase"] = string(target)
	}
	return true
}

// handlePutTaskContent serves PUT /api/v1/tasks/{id}/content. It replaces the
// markdown body and leaves the frontmatter block byte for byte as it was, which
// is why it goes through the raw bytes rather than through the patch path.
func handlePutTaskContent(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request contentRequest
		if !decodeBodyLimited(w, r, &request, maxTaskBodyBytes) {
			return
		}
		if request.Body == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid_body",
				"reason": "body is required; send {\"body\": \"...\"} to replace the content",
			})
			return
		}
		document, ok := loadDocument(ctx, w, deps, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		replaced := replaceBody(string(document.raw), *request.Body)
		if document.writer == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":  "vault_write_unavailable",
				"reason": "this document was loaded for reading and has no writer",
				"vault":  document.vault,
				"path":   document.item.Path,
			})
			return
		}
		if !document.writeDocumentPage(ctx, w, deps, []byte(replaced)) {
			return
		}
		document.raw = []byte(replaced)
		evictDocument(deps, document)
		writeJSON(w, http.StatusOK, document.view())
	}
}

// replaceBody swaps the markdown body and keeps the frontmatter block untouched.
// A file with no parseable frontmatter is replaced wholesale, because there is
// no block to preserve and guessing one would invent a document.
func replaceBody(raw, body string) string {
	end := frontmatterEnd(raw)
	if end < 0 {
		return body
	}
	// raw[:end] ends with the closing delimiter and its newline, so the body
	// follows directly: taskBody strips exactly one newline there, and adding a
	// second would come back as a leading blank line on every later read.
	return raw[:end] + body
}

// handleCreateTask serves POST /api/v1/tasks. The caller names the task and the
// server owns the filename: a title that cannot be a filename is refused rather
// than sanitised, because a silently rewritten name is a task the caller cannot
// find again.
func handleCreateTask(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// A create always lands in the primary vault: the filename is derived from
		// the title and the occupied-path check reads the primary's tree, so
		// honouring a vault name here would need that whole path re-derived per
		// vault. Refusing is the honest answer — falling through would create the
		// task in the primary vault under a request that named another.
		if vault := vaultParam(r); !deps.isPrimaryVault(vault) {
			writeJSON(w, http.StatusNotImplemented, map[string]string{
				"error":  "vault_write_unsupported",
				"reason": "creating a task in a named non-primary vault is not supported",
				"vault":  vault,
			})
			return
		}
		var request createRequest
		if !decodeBodyLimited(w, r, &request, maxTaskBodyBytes) {
			return
		}
		title := strings.TrimSpace(request.Title)
		if !validTaskTitle(title) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid_title",
				"title": title,
			})
			return
		}
		path := filepath.ToSlash(filepath.Join(deps.tasksDir, title+".md"))
		if _, err := os.Stat(filepath.Join(deps.vaultPath, filepath.FromSlash(path))); err == nil {
			answerOccupiedPath(ctx, w, deps, request, title, path)
			return
		}
		if !archiveReadyForVault(w, deps, "") {
			return
		}
		entry, state, archived := deps.index.LookupArchivedTaskAny(
			title, vaultapi.Slugify(title),
		)
		if state != vaultapi.ArchiveReady {
			writeArchiveMiss(w, state)
			return
		}
		if archived {
			answerArchivedOccupant(ctx, w, deps, request, title, path, entry)
			return
		}
		createLiveTask(ctx, w, deps, request, title, path)
	}
}

// createLiveTask writes a new live task page and answers 201. It is the
// archive-free path: an archived occupant was answered before this runs.
func createLiveTask(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	request createRequest,
	title, path string,
) {
	frontmatter, ok := prepareCreateFrontmatter(w, deps, request.Frontmatter, path, "")
	if !ok {
		return
	}
	rendered, ok := renderCreateDocument(ctx, w, frontmatter, request.Body)
	if !ok {
		return
	}
	if err := deps.writer.WriteFile(ctx, path, []byte(rendered)); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error":  "git_rest_failed",
			"reason": err.Error(),
			"path":   path,
		})
		return
	}
	evictDocumentPath(deps, deps.vaultPath, path)
	indexCreatedTask(ctx, deps, path, frontmatter, rendered)
	sweepArchiveAfterWrite(
		ctx, deps.index, deps.writer, path,
		taskIdentifierFromMap(frontmatter), "", request.Reopen == reopenTerminal,
	)
	writeJSON(w, http.StatusCreated, TaskDocument{
		ID:              fmt.Sprint(frontmatter["task_identifier"]),
		Title:           title,
		Path:            path,
		Frontmatter:     frontmatter,
		Body:            request.Body,
		WikilinkTargets: frontmatterWikilinkTargets(frontmatter),
	})
}

// answerOccupiedPath answers a create whose title path is already taken, and the
// right answer depends on the occupant — so the refusal names it. It used to
// answer with `id: title`, which is the address the caller had just sent: the
// caller learned nothing it did not already know, and could not tell "same task,
// terminal, reopen" from "different task, disambiguate the title" without a
// second read it had no address for.
//
// ⚠️ The occupant is resolved by PATH, never through index.GetTask(title). That is
// a shared address space — identifier, name and slug all resolve there — so a page
// whose task_identifier equals this title wins the lookup, and this branch would
// then judge ITS status and overwrite the file at `path`, which belongs to a
// different task. Reachable through the API in three calls: create "Bravo"
// carrying task_identifier "Alpha" (its file is Bravo.md, so nothing collides),
// create "Alpha" carrying task_identifier "task-1", then reopen "Alpha" — GetTask
// resolves to Bravo, reads its terminal status, and a 200 replaces the live
// Alpha.md.
func answerOccupiedPath(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	request createRequest,
	title string,
	path string,
) {
	occupant, found := occupantAtPath(ctx, deps, title)
	if !found || request.Reopen != reopenTerminal {
		writeTaskExists(w, path, occupant, found)
		return
	}
	if vaultapi.IsTerminalStatus(occupant.Status) {
		reopenTerminalTask(ctx, w, deps, request, path, occupant)
		return
	}
	// A live occupant holds the path. Reopening one would let two attempts share an
	// identity, which is the collision the vault's terminal-status rule exists to
	// prevent.
	//
	// A probe record is the one exception, and it is not an exception to that rule
	// but the case the rule mis-reads: a probe is re-driven on every tick with the
	// SAME identifier, so a live probe occupant is not a second attempt sharing an
	// identity — it is this attempt, re-issued. Refusing it kills the lane's probe
	// silently for as long as the record parks (measured 2026-11-11:
	// `probe-service-analysis-agent-dev` parked at human_review, every later tick
	// refused with `title … occupied`). isProbeReopen holds the exception to the
	// identifier test.
	if isProbeReopen(request, occupant) {
		reopenTerminalTask(ctx, w, deps, request, path, occupant)
		return
	}
	writeTaskExists(w, path, occupant, true)
}

// indexCreatedTask records the task a create or reopen just wrote, so the read
// path resolves it at once.
//
// It is called only after the write landed, and only with the bytes that landed:
// the index is fed the same frontmatter and content the file holds, through the
// same taskItem conversion a full build uses, so the two cannot describe the
// task differently.
//
// Skipping it is what made a create and the read that follows it disagree for up
// to one refresh interval: the index is rebuilt only when the working tree's
// HEAD moves, and a caller that creates a task and then addresses it — the
// executor's probe publishes create-task and update-frontmatter back to back —
// got a 404 for a task that existed. Measured on dev 2026-11-09: the update ran
// 4 ms after the create and was dropped with "task not found".
func indexCreatedTask(
	ctx context.Context,
	deps writeDeps,
	path string,
	frontmatter map[string]any,
	rendered string,
) {
	modified := deps.clock.Now().Time()
	deps.index.UpsertTask(ctx, domain.NewPage(
		frontmatter,
		domain.FileMetadata{
			Name:         strings.TrimSuffix(filepath.Base(path), ".md"),
			FilePath:     filepath.Join(deps.vaultPath, filepath.FromSlash(path)),
			ModifiedDate: &modified,
		},
		domain.Content(rendered),
	))
}

// occupantAtPath reads the page that actually occupies a title path and returns
// its identifier and status.
//
// ⚠️ It deliberately does not use index.GetTask(title): that resolves identifier,
// name and slug in one key space, so a page whose task_identifier happens to equal
// this title shadows the real occupant. Judging the shadow's status and then
// writing the path would destroy a live task — the sequence is spelled out at the
// call site. Reading the page the caller is about to overwrite is the only
// answer that cannot be shadowed.
func occupantAtPath(
	ctx context.Context,
	deps writeDeps,
	title string,
) (vaultapi.TaskItem, bool) {
	page, err := deps.store.ReadPage(ctx, deps.vaultPath, deps.tasksDir, title)
	if err != nil {
		return vaultapi.TaskItem{}, false
	}
	frontmatter, err := storage.ParseFrontmatterMap(ctx, []byte(string(page.Content)))
	if err != nil {
		return vaultapi.TaskItem{}, false
	}
	// Both values are normalised the way the index normalises them, because
	// IsTerminalStatus is fed the index's TaskItem.Status elsewhere: comparing a
	// raw string here and a normalised one there is exactly the drift one shared
	// predicate is supposed to prevent. An absent or unparseable status normalises
	// to "" — not terminal — so a page whose status cannot be read can never
	// authorise replacing itself.
	status := ""
	if raw, present := frontmatter["status"]; present {
		if normalized, ok := domain.NormalizeTaskStatus(fmt.Sprint(raw)); ok {
			status = string(normalized)
		}
	}
	// A page with no task_identifier is addressed by its slug, and saying so is
	// better than advertising the string "<nil>" in the refusal.
	identifier := ""
	if raw, present := frontmatter["task_identifier"]; present {
		identifier = fmt.Sprint(raw)
	}
	// task_type is carried for isProbeReopen, which compares it to one literal. It
	// is read raw rather than normalised: this handler owns no task_type vocabulary,
	// and inventing one here would make the probe predicate disagree with whatever
	// writes the field.
	taskType := ""
	if raw, present := frontmatter["task_type"]; present {
		taskType = fmt.Sprint(raw)
	}
	return vaultapi.TaskItem{
		ID:       identifier,
		Title:    title,
		Status:   status,
		TaskType: taskType,
	}, true
}

// probeTaskType is the task_type of a healthcheck probe record: a page that is
// rewritten in place by every tick of the probe that owns it, rather than once
// per attempt.
const probeTaskType = "healthcheck"

// isProbeReopen reports whether a NON-terminal occupant may be replaced because it
// is a probe record being re-driven by its own tick.
//
// The identity guarantee is the identifier test: the request must carry the
// occupant's OWN task_identifier. Two different identifiers at one path still
// collide exactly as before, and the recurring carve-out is untouched — it lives
// in the controller and is keyed on terminal status, so it never reaches here.
func isProbeReopen(request createRequest, occupant vaultapi.TaskItem) bool {
	if occupant.TaskType != probeTaskType || occupant.ID == "" {
		return false
	}
	supplied, present := request.Frontmatter["task_identifier"]
	return present && fmt.Sprint(supplied) == occupant.ID
}

// writeTaskExists answers a create that collided, naming the occupant rather than
// echoing the title the caller sent. `id` keeps its original meaning — the title —
// so an existing caller reading it is unaffected; task_identifier and status are
// additive, and they are what let a caller decide reopen-versus-disambiguate
// without a second read it has no address for.
func writeTaskExists(
	w http.ResponseWriter,
	path string,
	occupant vaultapi.TaskItem,
	found bool,
) {
	payload := map[string]string{
		"error": "task_exists",
		"id":    strings.TrimSuffix(filepath.Base(path), ".md"),
		"path":  path,
	}
	if found {
		// Only the fields that are actually present: a page addressed by its slug
		// has no task_identifier, and advertising "<nil>" would be the misleading
		// payload this refusal exists to replace.
		if occupant.ID != "" {
			payload["task_identifier"] = occupant.ID
		}
		if occupant.Status != "" {
			payload["status"] = occupant.Status
		}
	}
	writeJSON(w, http.StatusConflict, payload)
}

// reopenTerminal replaces a task whose status is terminal — or a live probe
// occupant re-driven by its own tick, see isProbeReopen — with the request's own
// frontmatter and body.
//
// ⚠️ It REPLACES rather than merges, and that is the whole reason this is a mode
// on create rather than a read-then-PATCH: PATCH merges an allowlist, so a
// reopened task would keep the previous attempt's completed_date, recovery_sha,
// superseded_by and terminal phase. That is not a reopen, it is a live task
// wearing a dead task's history.
func reopenTerminalTask(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	request createRequest,
	path string,
	occupant vaultapi.TaskItem,
) {
	title := strings.TrimSpace(request.Title)
	frontmatter, ok := prepareCreateFrontmatter(
		w, deps, request.Frontmatter, path, archivedLeftoverPathForTitle(deps.index, title),
	)
	if !ok {
		return
	}
	rendered, ok := renderCreateDocument(ctx, w, frontmatter, request.Body)
	if !ok {
		return
	}
	if err := deps.writer.WriteFile(ctx, path, []byte(rendered)); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error":  "git_rest_failed",
			"reason": err.Error(),
			"path":   path,
		})
		return
	}
	evictDocumentPath(deps, deps.vaultPath, path)
	indexCreatedTask(ctx, deps, path, frontmatter, rendered)
	sweepArchiveAfterWrite(
		ctx, deps.index, deps.writer, path,
		taskIdentifierFromMap(frontmatter), occupant.ID, true,
	)
	writeJSON(w, http.StatusOK, TaskDocument{
		ID:              fmt.Sprint(frontmatter["task_identifier"]),
		Title:           title,
		Path:            path,
		Frontmatter:     frontmatter,
		Body:            request.Body,
		Reopened:        true,
		WikilinkTargets: frontmatterWikilinkTargets(frontmatter),
	})
}

// archivedLeftoverPathForTitle returns the archived path of a same-title
// leftover copy of the page being reopened, or "" when the index holds none.
// The reopened live page replaces that leftover, so the collision guard exempts
// it while any other archived page holding the identifier still collides.
func archivedLeftoverPathForTitle(index *vaultapi.Index, title string) string {
	if index == nil || title == "" {
		return ""
	}
	entry, _, archived := index.LookupArchivedTaskAny(title, vaultapi.Slugify(title))
	if !archived || entry.Title != title {
		return ""
	}
	return entry.Path
}

// archiveReadyForIdentifierWrite reports whether a write that creates a page or
// persists a task_identifier in the primary vault may proceed: while the archive
// has not been scanned successfully the table is empty and cannot prove the
// identifier is free, so the write fails closed with 503 and writes nothing. It
// is the one guard every such write calls.
func archiveReadyForIdentifierWrite(w http.ResponseWriter, deps writeDeps) bool {
	return archiveReadyForVault(w, deps, "")
}

// archiveReadyForVault reports whether the archive of the vault a write targets
// has been scanned successfully. The vault is resolved the way the write
// resolved it — the primary for an unnamed or primary vault, otherwise the named
// attached vault — so an attached vault's archive state is never judged by the
// primary's.
func archiveReadyForVault(w http.ResponseWriter, deps writeDeps, vault string) bool {
	target := deps.index
	if !deps.isPrimaryVault(vault) {
		index, ok := deps.index.VaultIndex(vault)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return false
		}
		target = index
	}
	if target.ArchiveState() == vaultapi.ArchiveReady {
		return true
	}
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "archive_index_unavailable",
	})
	return false
}

// archivedOccupant builds the occupant identity a create refusal names for an
// archived page, so the caller can tell which archived record holds the title or
// identifier.
func archivedOccupant(entry vaultapi.ArchiveEntry) vaultapi.TaskItem {
	// ID stays empty when the page carries no task_identifier: writeTaskExists
	// then omits task_identifier from the payload, as the live occupant path does.
	return vaultapi.TaskItem{
		ID:     entry.TaskIdentifier,
		Title:  entry.Title,
		Path:   entry.Path,
		Status: entry.Status,
	}
}

// prepareCreateFrontmatter validates the caller's frontmatter and returns it
// ready to serialise, answering the request itself when any of it is refused.
// exemptArchivePath is the archived page this request is reopening or healing;
// it is exempt from the supplied-identifier collision check, and only it.
func prepareCreateFrontmatter(
	w http.ResponseWriter,
	deps writeDeps,
	fields map[string]any,
	path string,
	exemptArchivePath string,
) (map[string]any, bool) {
	// Every create and reopen persists a task_identifier here, so the guard
	// lives at this one place.
	if !archiveReadyForIdentifierWrite(w, deps) {
		return nil, false
	}
	frontmatter := fields
	if frontmatter == nil {
		frontmatter = map[string]any{}
	}
	if code := fieldRefusal(w, frontmatter, createFields, path); code != "" {
		return nil, false
	}
	if !createValues(w, frontmatter, path) {
		return nil, false
	}
	// A create with an operator flag is a flag being set, so it follows the same
	// rule as a PATCH. Provenance is the caller's here: nothing is stamped.
	setRunningIfOperatorFlagged(frontmatter, nil)
	applySessionHostRule(frontmatter, nil, func(key string) { delete(frontmatter, key) })
	// A caller-supplied identifier is accepted only when nothing answers to it. Two
	// pages sharing one identifier make one of them unaddressable: the index
	// resolves whichever it saw last, so the other silently disappears.
	//
	// ⚠️ The page AT `path` is exempt, because this write replaces it. A reopen
	// reaches here with the occupant's own identifier — the whole point is to
	// rewrite that record — and counting it as a duplicate of itself refused every
	// reopen with a 409 that named the caller's own identifier. That answer is
	// indistinguishable at the caller from "the title is occupied", so a probe
	// re-creating the record it already owns could never get past it (measured
	// 2026-11-09 on nuke prod: all 17 `-prod` probe lanes were refused in one
	// 27-second window, and only three failure lines reached the log because the
	// result sender's failure line passes a 10-second rate sampler). An identifier
	// carried by a DIFFERENT page is still refused — that is the collision this
	// guard exists to catch.
	if supplied, present := frontmatter["task_identifier"]; present {
		identifier := fmt.Sprint(supplied)
		if existing, found, _ := deps.index.GetTask(identifier); found &&
			filepath.ToSlash(existing.Path) != path {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "task_exists",
				"id":    identifier,
				"path":  path,
			})
			return nil, false
		}
		if !archiveIdentifierFree(w, deps, identifier, exemptArchivePath) {
			return nil, false
		}
		return frontmatter, true
	}
	// A task without an identifier is addressable only by its filename, which
	// changes the moment someone renames the page. The server mints one so the
	// created task is addressable by identifier from the first request.
	frontmatter["task_identifier"] = uuid.NewString()
	return frontmatter, true
}

// archiveIdentifierFree answers the request when a caller-supplied identifier
// belongs to an archived page other than the one this request reopens or heals.
// The identifier is resolved across every archive key (task_identifier, title,
// slug and path) under one read lock, so an identifier that shadows another
// archived page by title or slug is refused just like an identifier collision;
// only the exempt archived page (the same-title leftover being replaced) is
// allowed to hold it.
func archiveIdentifierFree(
	w http.ResponseWriter,
	deps writeDeps,
	identifier, exemptArchivePath string,
) bool {
	entry, state, archived := deps.index.LookupArchivedTask(identifier)
	if state != vaultapi.ArchiveReady {
		writeArchiveMiss(w, state)
		return false
	}
	if archived && entry.Path != exemptArchivePath {
		writeArchivedIdentifierConflict(w, identifier, entry.Path)
		return false
	}
	return true
}

// writeArchivedIdentifierConflict answers a supplied identifier that an archived
// page already holds.
func writeArchivedIdentifierConflict(w http.ResponseWriter, identifier, archivedPath string) {
	writeJSON(w, http.StatusConflict, map[string]string{
		"error": "task_exists",
		"id":    identifier,
		"path":  archivedPath,
	})
}

// validTaskTitle reports whether a title can be a vault filename. The vault uses
// the page title as the filename, so a separator or a traversal segment would
// write outside the tasks directory.
func validTaskTitle(title string) bool {
	if title == "" || title == "." || title == ".." {
		return false
	}
	return !strings.ContainsAny(title, "/\\\x00")
}
