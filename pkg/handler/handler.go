// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package handler owns the HTTP surface: the five canonical admin endpoints and
// the typed /api/v1 read endpoints.
package handler

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	libhttp "github.com/bborbe/http"
	liblog "github.com/bborbe/log"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"
	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/publisher"
	"github.com/bborbe/vault-api/pkg/stream"
)

// NewHandler builds the service router. When gatewaySecret is non-empty every
// /api/v1/* request must carry it in X-Gateway-Secret; the admin endpoints stay
// unauthenticated, matching the fleet's contract.
//
// The write endpoints need five things the read endpoints do not: vaultPath, to
// read the original bytes before re-rendering them; vaultName, which stamps the
// change event so a consumer sharing one topic across vaults can tell its own
// tasks apart; writer, to hand the rendered file to git-rest; clock, so an
// approval's instant is injected rather than read from the wall clock; and
// taskPublisher, which turns a landed write into a change event.
func NewHandler(
	ctx context.Context,
	index *vaultapi.Index,
	store storage.PageStorage,
	gatewaySecret string,
	vaultPath string,
	tasksDir string,
	vaultName string,
	writer gitrest.Client,
	clock libtime.CurrentDateTime,
	taskPublisher publisher.TaskPublisher,
	refs gitrest.RefClient,
	links *vaultapi.LinkRegistry,
	changes ...*stream.Hub,
) http.Handler {
	return newHandler(
		ctx, index, store, gatewaySecret, vaultPath, tasksDir, vaultName, writer, clock,
		taskPublisher, refs, links, LockDeps{}, changes...,
	)
}

// NewHandlerWithLocks builds the service router like NewHandler, additionally
// registering the task-file lock routes when lock.Enabled is true and a lock
// client is supplied. With lock.Enabled false (or a nil client) no lock route is
// registered and every lock path answers 404.
func NewHandlerWithLocks(
	ctx context.Context,
	index *vaultapi.Index,
	store storage.PageStorage,
	gatewaySecret string,
	vaultPath string,
	tasksDir string,
	vaultName string,
	writer gitrest.Client,
	clock libtime.CurrentDateTime,
	taskPublisher publisher.TaskPublisher,
	refs gitrest.RefClient,
	links *vaultapi.LinkRegistry,
	lock LockDeps,
	changes ...*stream.Hub,
) http.Handler {
	return newHandler(
		ctx, index, store, gatewaySecret, vaultPath, tasksDir, vaultName, writer, clock,
		taskPublisher, refs, links, lock, changes...,
	)
}

// newHandler is the shared router builder behind NewHandler and
// NewHandlerWithLocks.
func newHandler(
	ctx context.Context,
	index *vaultapi.Index,
	store storage.PageStorage,
	gatewaySecret string,
	vaultPath string,
	tasksDir string,
	vaultName string,
	writer gitrest.Client,
	clock libtime.CurrentDateTime,
	taskPublisher publisher.TaskPublisher,
	refs gitrest.RefClient,
	links *vaultapi.LinkRegistry,
	lock LockDeps,
	changes ...*stream.Hub,
) http.Handler {
	deps := writeDeps{
		index:            index,
		store:            store,
		vaultPath:        vaultPath,
		tasksDir:         tasksDir,
		goalsDir:         index.GoalsDir(),
		topicsDir:        index.TopicsDir(),
		vault:            vaultName,
		writer:           writer,
		clock:            clock,
		publisher:        taskPublisher,
		gatewaySecret:    gatewaySecret,
		dailyDir:         index.DailyDir(),
		decisionsDir:     index.DecisionsDir(),
		objectivesDir:    index.ObjectivesDir(),
		decisionRecordMu: &sync.Mutex{},
		docCache:         newDocumentCache(),
		// The ref-qualified read needs nothing but the vault path, so it is
		// constructed here rather than threaded through every caller.
		differ: vaultapi.NewGitDiffer(vaultPath),
		lock:   lock,
	}

	router := mux.NewRouter()
	router.Path("/healthz").Handler(libhttp.NewPrintHandler("OK"))
	router.Path("/readiness").HandlerFunc(handleReadiness(index))
	router.Path("/metrics").Handler(promhttp.Handler())
	router.Path("/setloglevel/{level}").
		Handler(liblog.NewSetLoglevelHandler(ctx, liblog.NewLogLevelSetter(2, 5*time.Minute)))
	router.Path("/gc").Handler(libhttp.NewGarbageCollectorHandler())
	// Profiling, gated per request: the admin server binds :9090 on every
	// interface, so a bind-time gate would mount nothing. Off-loopback callers
	// get 404; forwarded headers are ignored, so a proxy cannot launder one in.
	if libhttp.RegisterPprofIfLoopbackRequest(router) {
		glog.V(2).Infof("pprof endpoints mounted with a per-request loopback gate")
	}

	api := router.PathPrefix("/api/v1").Subrouter()
	if gatewaySecret != "" {
		api.Use(gatewaySecretMiddleware(gatewaySecret))
	}
	registerAPIRoutes(api, deps, index, store, clock, links, refs, changes)

	return router
}

// registerClaimRoutes wires the claim surface: the collection read plus the
// identifier-addressed acquire, renew, release and read for each scope.
//
// Claims are addressed by the object they are held on — a task identifier or a
// repository — never by a vault path. The transport under them is git-rest's
// claim refs; a caller never sees that vocabulary.
//
// The collection read is registered first because it is what tells a caller
// which of the identifier-addressed routes it needs to call at all.
func registerClaimRoutes(api *mux.Router, claimDeps ClaimDeps, index *vaultapi.Index) {
	api.Path("/claims").Methods(http.MethodGet).HandlerFunc(ListClaimsHandler(claimDeps))

	taskScope := TaskClaimScope(index)
	api.Path("/tasks/{id}/claim").Methods(http.MethodPost).
		HandlerFunc(AcquireClaimHandler(claimDeps, taskScope))
	api.Path("/tasks/{id}/claim/renew").Methods(http.MethodPost).
		HandlerFunc(RenewClaimHandler(claimDeps, taskScope))
	api.Path("/tasks/{id}/claim").Methods(http.MethodDelete).
		HandlerFunc(ReleaseClaimHandler(claimDeps, taskScope))
	api.Path("/tasks/{id}/claim").Methods(http.MethodGet).
		HandlerFunc(ReadClaimHandler(claimDeps, taskScope))

	repoScope := RepoClaimScope()
	api.Path("/repos/{owner}/{repo}/claim").Methods(http.MethodPost).
		HandlerFunc(AcquireClaimHandler(claimDeps, repoScope))
	api.Path("/repos/{owner}/{repo}/claim/renew").Methods(http.MethodPost).
		HandlerFunc(RenewClaimHandler(claimDeps, repoScope))
	api.Path("/repos/{owner}/{repo}/claim").Methods(http.MethodDelete).
		HandlerFunc(ReleaseClaimHandler(claimDeps, repoScope))
	api.Path("/repos/{owner}/{repo}/claim").Methods(http.MethodGet).
		HandlerFunc(ReadClaimHandler(claimDeps, repoScope))

	// A per-PR claim narrows the lock from the repository to one pull request,
	// so two reviews of the same repository can run at once. The executor holds
	// this claim alongside the repository one and recovers the pair by task id.
	prScope := PRClaimScope()
	api.Path("/repos/{owner}/{repo}/pulls/{number}/claim").Methods(http.MethodPost).
		HandlerFunc(AcquireClaimHandler(claimDeps, prScope))
	api.Path("/repos/{owner}/{repo}/pulls/{number}/claim/renew").Methods(http.MethodPost).
		HandlerFunc(RenewClaimHandler(claimDeps, prScope))
	api.Path("/repos/{owner}/{repo}/pulls/{number}/claim").Methods(http.MethodDelete).
		HandlerFunc(ReleaseClaimHandler(claimDeps, prScope))
	api.Path("/repos/{owner}/{repo}/pulls/{number}/claim").Methods(http.MethodGet).
		HandlerFunc(ReadClaimHandler(claimDeps, prScope))
}

// handleReadiness serves GET /readiness. Without a query parameter it answers
// the primary vault's readiness — the body every caller that predates
// per-vault readiness expects. `?vault=<name>` scopes the answer to one named
// vault this instance serves: the primary when the name matches, otherwise an
// attached vault, whose own readiness is otherwise only summarised in the
// primary's `unavailable_vaults` (a name with no reason and no state fields).
func handleReadiness(index *vaultapi.Index) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		vault, ok := readinessVault(w, r.URL.Query())
		if !ok {
			return
		}
		var readiness vaultapi.Readiness
		if vault == "" {
			readiness = index.Readiness()
		} else {
			named, found := index.ReadinessFor(vault)
			if !found {
				writeJSON(w, http.StatusNotFound, map[string]string{
					"error": "unknown_vault",
					"vault": vault,
				})
				return
			}
			readiness = named
		}
		status := http.StatusOK
		if !readiness.Ready {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, readiness)
	}
}

// readinessVault reads the optional ?vault= scope for GET /readiness. An absent
// parameter means the primary vault. An unknown parameter, an empty value or a
// multi-value spelling is refused rather than ignored: a typo that silently
// answers for the primary reads exactly like a healthy primary, which is the
// silent-wrongness this endpoint exists to remove.
func readinessVault(w http.ResponseWriter, query url.Values) (string, bool) {
	for name := range query {
		if name != "vault" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "unknown_filter",
				"filter": name,
			})
			return "", false
		}
	}
	if _, present := query["vault"]; !present {
		return "", true
	}
	vaults := multiValues(query, "vault")
	if len(vaults) != 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_filter",
			"filter": "vault",
			"reason": "vault names exactly one vault; omit the parameter to leave it unset",
		})
		return "", false
	}
	return vaults[0], true
}

// taskListFilters is every query parameter GET /api/v1/tasks serves. A parameter
// outside this set is refused rather than ignored: the handler used to drop what
// it did not recognise and return every task, so a caller whose filter was
// misspelled or unsupported read the whole vault as its match set — the exact
// silent-wrongness this surface exists to remove.
var taskListFilters = map[string]bool{
	"assignee":      true,
	"vault":         true,
	"status":        true,
	"phase":         true,
	"goal":          true,
	"cluster":       true,
	"task_type":     true,
	"short_id":      true,
	"updated_since": true,
	"flag":          true,
	"due":           true,
	// running selects the rows whose frontmatter carries `running: true`, so a
	// consumer wanting those few rows asks for them instead of listing every task
	// and discarding the rest.
	"running": true,
	// fields is a projection, not a filter: it narrows each row to the named JSON
	// fields without changing the row set. Accepted here so the unknown-filter
	// guard does not reject it.
	"fields": true,
	// fresh=1 rebuilds the index from the working tree before answering. It is a
	// read modifier, not a filter: it is accepted here so the unknown-filter guard
	// does not reject it, and handled in handleListTasks rather than TaskFilter.
	"fresh": true,
}

func handleListTasks(
	index *vaultapi.Index,
	store storage.PageStorage,
	clock libtime.CurrentDateTime,
	cache *listCache,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		filter, ok := parseTaskListFilter(w, query, clock)
		if !ok {
			return
		}
		fields, ok := parseFields[vaultapi.TaskItem](w, query)
		if !ok {
			return
		}
		// fresh rebuilds from the working tree before answering, so a caller that
		// cannot tolerate a divergent cached set (the ownership metric) reads what is
		// on disk now rather than whatever an earlier build published. The cached set
		// can be wrong while its head reads current, and only a read of the tree
		// settles it. A rebuild that cannot reach a stable HEAD answers 503, and the
		// caller keeps its last good reading instead of publishing a stale one. The
		// rebuild and the query run under one lock, so a refresh-loop build cannot
		// swap a different set in between them.
		fresh, ok := freshRequested(w, query)
		if !ok {
			return
		}
		if fresh {
			items, _, age, err := index.RebuildFreshQuery(r.Context(), store, filter)
			if err != nil {
				// The error can name internal vault paths, so it is logged here and
				// never echoed to the client; the body carries only the stable code,
				// matching the not_found/unauthorized shape.
				glog.Warningf("fresh task read failed: %v", err)
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{
					"error": "index_not_fresh",
				})
				return
			}
			excluded := index.ListExcluded(r.Context(), filter, vaultValues(query))
			writeTaskList(w, index, items, excluded, age, fields)
			return
		}
		writeCachedTaskList(r.Context(), w, index, cache, filter, fields, query)
	}
}

// writeTaskList answers one /tasks list request, honouring the `fields`
// projection when the caller asked for one.
//
// It exists so the two query paths — cached and fresh — cannot drift in what they
// serve, which is the failure the `fresh` branch already had to fix once.
func writeTaskList(
	w http.ResponseWriter,
	index *vaultapi.Index,
	items []vaultapi.TaskItem,
	excluded []vaultapi.ExcludedPage,
	age int64,
	fields map[string]struct{},
) {
	if fields != nil {
		writeJSON(w, http.StatusOK, vaultapi.ListResponse[any]{
			Items:           projectRows(items, fields),
			Total:           len(items),
			Warnings:        len(excluded),
			Excluded:        excluded,
			IndexAgeSeconds: age,
			Vaults:          index.IndexedVaults(),
		})
		return
	}
	writeJSON(w, http.StatusOK, vaultapi.ListResponse[vaultapi.TaskItem]{
		Items:           items,
		Total:           len(items),
		Warnings:        len(excluded),
		Excluded:        excluded,
		IndexAgeSeconds: age,
		Vaults:          index.IndexedVaults(),
	})
}

// handleListAssignees serves GET /api/v1/assignees. It exists so the board's
// assignee dropdown is built from the index rather than from a full task list:
// a name that appears only on completed or aborted rows still appears here.
func handleListAssignees(index *vaultapi.Index) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		vaults := vaultValues(query)
		if _, present := query["vault"]; present && len(vaults) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid_filter",
				"filter": "vault",
				"reason": "a filter must name at least one vault; omit the parameter to leave it unset",
			})
			return
		}
		named, hasUnassigned := index.Assignees(vaults)
		writeJSON(w, http.StatusOK, vaultapi.AssigneeList{
			Named:         named,
			HasUnassigned: hasUnassigned,
		})
	}
}

// vaultValues collects every vault value a query carries — repeated
// (?vault=a&vault=b) or comma-separated (?vault=a,b). Empty segments are dropped
// here; a parameter carrying no value at all is refused before this runs.
func vaultValues(query url.Values) []string {
	var values []string
	for _, raw := range query["vault"] {
		for part := range strings.SplitSeq(raw, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				values = append(values, part)
			}
		}
	}
	return values
}

// parseTaskListFilter validates every parameter and builds the TaskFilter for one
// list request. It writes the 400 and returns false on any refused parameter, so
// handleListTasks stays one call deep. Every refusal exists to stop a filter from
// silently widening to the whole vault.
func parseTaskListFilter(
	w http.ResponseWriter,
	query url.Values,
	clock libtime.CurrentDateTime,
) (vaultapi.TaskFilter, bool) {
	for name := range query {
		if !taskListFilters[name] {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "unknown_filter",
				"filter": name,
			})
			return vaultapi.TaskFilter{}, false
		}
		// A declared filter sent with an empty value is refused too. query.Get
		// cannot tell `?task_type=` from an absent parameter, so treating it as
		// unset would return the whole vault for a caller who meant to narrow it
		// — the same silent widening the unknown_filter branch prevents.
		if query.Get(name) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid_filter",
				"filter": name,
				"reason": "a filter must carry a value; omit the parameter to leave it unset",
			})
			return vaultapi.TaskFilter{}, false
		}
	}
	// A multi-value filter that survives the empty check above but yields no
	// values — `?status=,` or `?task_type=,,` — would otherwise apply no filter
	// at all and return the whole vault, which is the silent widening the empty
	// check exists to prevent. Splitting happens here so the refusal can name it.
	statuses := multiValues(query, "status")
	phases := multiValues(query, "phase")
	taskTypes := multiValues(query, "task_type")
	for name, values := range map[string][]string{
		"status":    statuses,
		"phase":     phases,
		"task_type": taskTypes,
	} {
		if _, present := query[name]; present && len(values) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid_filter",
				"filter": name,
				"reason": "a filter must name at least one value; omit the parameter to leave it unset",
			})
			return vaultapi.TaskFilter{}, false
		}
	}
	// vault is single-valued. The multi-value spellings the other filters accept
	// would otherwise silently narrow to the first value (`?vault=a&vault=b`) or
	// match nothing (`?vault=a,b`, `?vault=,`), so they are refused instead.
	vaults := multiValues(query, "vault")
	if _, present := query["vault"]; present && len(vaults) != 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_filter",
			"filter": "vault",
			"reason": "vault names exactly one vault; omit the parameter to leave it unset",
		})
		return vaultapi.TaskFilter{}, false
	}
	vault := ""
	if len(vaults) == 1 {
		vault = vaults[0]
	}
	updatedSince, ok := parseUpdatedSince(w, query.Get("updated_since"))
	if !ok {
		return vaultapi.TaskFilter{}, false
	}
	bools, ok := parseBoolFilters(w, query, "flag", "running")
	if !ok {
		return vaultapi.TaskFilter{}, false
	}
	dueNow, ok := parseDueFilter(w, query)
	if !ok {
		return vaultapi.TaskFilter{}, false
	}
	return vaultapi.TaskFilter{
		Assignee:     query.Get("assignee"),
		Vault:        vault,
		Statuses:     statuses,
		Phases:       phases,
		Goal:         query.Get("goal"),
		Cluster:      query.Get("cluster"),
		TaskTypes:    taskTypes,
		ShortID:      query.Get("short_id"),
		UpdatedSince: updatedSince,
		Flag:         bools["flag"],
		Running:      bools["running"],
		DueNow:       dueNow,
		Now:          time.Time(clock.Now()),
	}, true
}

// multiValues collects every value a repeated or comma-separated query parameter
// carries, so a caller can name several in one request — repeated
// (?status=a&status=b) or comma-separated (?status=a,b). Empty segments are
// dropped here; a parameter carrying no value at all is refused before this runs.
func multiValues(query url.Values, key string) []string {
	var values []string
	for _, raw := range query[key] {
		for part := range strings.SplitSeq(raw, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				values = append(values, part)
			}
		}
	}
	return values
}

// parseUpdatedSince reads an RFC3339 bound for the updated_since filter. An
// unparseable value is refused rather than dropped, because a filter that
// silently disappears returns every task and reads as a successful query.
func parseUpdatedSince(w http.ResponseWriter, raw string) (*time.Time, bool) {
	if raw == "" {
		return nil, true
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_filter",
			"filter": "updated_since",
			"reason": "expected an RFC3339 timestamp",
		})
		return nil, false
	}
	return &parsed, true
}

// goalTopicQuery parses the filters the goal and topic lists honour: `flag`
// (bool) and `status` (string). An omitted filter is left unset; a `status`
// filter lets a consumer select in_progress rows server-side, so a widening that
// wants an unflagged topic-declared goal does not have to fetch and discard every
// completed and backlog row client-side.
//
// A parameter this endpoint does not implement is refused rather than ignored,
// for the same reason /tasks refuses one: a caller that believes it narrowed a
// result it did not is worse served than a caller told the filter does not exist.
// Before this existed the goal and topic lists read no query at all, so
// `?flag=true` silently returned every row — which is how the flagged tick came
// to parse goal pages itself.
func goalTopicQuery(w http.ResponseWriter, r *http.Request) (
	flag, running *bool, status string, ok bool,
) {
	query := r.URL.Query()
	for name := range query {
		if name != "flag" && name != "status" && name != "running" && name != fieldsFilter {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "unknown_filter",
				"filter": name,
			})
			return nil, nil, "", false
		}
		if strings.TrimSpace(query.Get(name)) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid_filter",
				"filter": name,
				"reason": "a filter must carry a value; omit the parameter to leave it unset",
			})
			return nil, nil, "", false
		}
	}
	bools, ok := parseBoolFilters(w, query, "flag", "running")
	if !ok {
		return nil, nil, "", false
	}
	status = strings.TrimSpace(query.Get("status"))
	return bools["flag"], bools["running"], status, true
}

func handleListGoals(index *vaultapi.Index) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flag, running, status, ok := goalTopicQuery(w, r)
		if !ok {
			return
		}
		fields, ok := parseFields[vaultapi.GoalItem](w, r.URL.Query())
		if !ok {
			return
		}
		items, warnings, age := index.QueryGoals()
		filtered := make([]vaultapi.GoalItem, 0, len(items))
		for _, item := range items {
			if flag != nil && item.Flag != *flag {
				continue
			}
			if running != nil && item.Running != *running {
				continue
			}
			if status != "" && item.Status != status {
				continue
			}
			filtered = append(filtered, item)
		}
		writeGoalTopicList(w, index, filtered, warnings, age, fields)
	}
}

// handleGetGoal resolves one goal by identifier or filename slug. A `?vault=`
// name is served from that vault alone: a vault this instance does not serve is
// a 404 unknown_vault, and an id the named vault does not hold is a 404 even
// when the primary holds the same id. An unnamed read stays on the primary.
func handleGetGoal(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := mux.Vars(r)["id"]
		if vault := vaultParam(r); vault != "" && !deps.isPrimaryVault(vault) {
			if !deps.index.HasVault(vault) {
				writeUnknownVault(w, vault)
				return
			}
			item, _, invalid, found := deps.index.GetGoalInVault(vault, id)
			if !found {
				writeMissingPage(w, invalid, id)
				return
			}
			writeJSON(w, http.StatusOK, item)
			return
		}
		item, found, invalid := deps.index.GetGoal(id)
		if found {
			writeJSON(w, http.StatusOK, item)
			return
		}
		if invalid != "" {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error":  "invalid_frontmatter",
				"reason": invalid,
				"path":   id,
			})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
	}
}

func handleListTopics(index *vaultapi.Index) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flag, running, status, ok := goalTopicQuery(w, r)
		if !ok {
			return
		}
		fields, ok := parseFields[vaultapi.TopicItem](w, r.URL.Query())
		if !ok {
			return
		}
		items, warnings, age := index.QueryTopics()
		filtered := make([]vaultapi.TopicItem, 0, len(items))
		for _, item := range items {
			if flag != nil && item.Flag != *flag {
				continue
			}
			if running != nil && item.Running != *running {
				continue
			}
			if status != "" && item.Status != status {
				continue
			}
			filtered = append(filtered, item)
		}
		writeGoalTopicList(w, index, filtered, warnings, age, fields)
	}
}

// writeGoalTopicList answers one /goals or /topics request, honouring the
// `fields` projection when the caller asked for one.
func writeGoalTopicList[T any](
	w http.ResponseWriter,
	index *vaultapi.Index,
	items []T,
	warnings int,
	age int64,
	fields map[string]struct{},
) {
	if fields != nil {
		writeJSON(w, http.StatusOK, vaultapi.ListResponse[any]{
			Items:           projectRows(items, fields),
			Total:           len(items),
			Warnings:        warnings,
			IndexAgeSeconds: age,
			Vaults:          index.IndexedVaults(),
		})
		return
	}
	writeJSON(w, http.StatusOK, vaultapi.ListResponse[T]{
		Items:           items,
		Total:           len(items),
		Warnings:        warnings,
		IndexAgeSeconds: age,
		Vaults:          index.IndexedVaults(),
	})
}

// handleGetTopic resolves one topic by identifier or filename slug, on the same
// vault-addressed terms as handleGetGoal. It exists so a consumer needs no page
// read to resolve a topic's flag or recorded manager session — the same two
// fields /goals/{id} serves.
func handleGetTopic(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := mux.Vars(r)["id"]
		if vault := vaultParam(r); vault != "" && !deps.isPrimaryVault(vault) {
			if !deps.index.HasVault(vault) {
				writeUnknownVault(w, vault)
				return
			}
			item, _, found := deps.index.GetTopicInVault(vault, id)
			if !found {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
				return
			}
			writeJSON(w, http.StatusOK, item)
			return
		}
		item, found := deps.index.GetTopic(id)
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

// parseBoolFilter reads an optional boolean filter. An absent parameter yields
// nil; a present one must parse as true/false, so a typo is refused rather than
// silently widening the result to every row.
func parseBoolFilter(
	w http.ResponseWriter,
	query url.Values,
	name string,
) (*bool, bool) {
	raw, present := query[name]
	if !present {
		return nil, true
	}
	switch strings.ToLower(strings.TrimSpace(raw[0])) {
	case "true":
		value := true
		return &value, true
	case "false":
		value := false
		return &value, true
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_filter",
			"filter": name,
			"reason": "expected true or false",
		})
		return nil, false
	}
}

// parseBoolFilters reads several optional boolean filters in one pass, keyed by
// name. An absent filter is left nil, so "unset" and "false" stay different
// queries. It exists so a handler that accepts more than one boolean stays under
// the function-length budget without dropping the refusal of an unparseable
// value.
func parseBoolFilters(
	w http.ResponseWriter,
	query url.Values,
	names ...string,
) (map[string]*bool, bool) {
	out := make(map[string]*bool, len(names))
	for _, name := range names {
		value, ok := parseBoolFilter(w, query, name)
		if !ok {
			return nil, false
		}
		out[name] = value
	}
	return out, true
}

// freshRequested reads the `fresh` read-modifier. An absent parameter yields
// false. A truthy spelling (1, true) asks for a rebuild, a falsy one (0, false)
// does not, and any other value is refused with 400 rather than silently treated
// as false: serving the cached set for `fresh=true` or `fresh=2` is exactly the
// stale read the flag exists to prevent, so an unrecognised value must not pass
// as "no rebuild".
func freshRequested(w http.ResponseWriter, query url.Values) (bool, bool) {
	raw, present := query["fresh"]
	if !present {
		return false, true
	}
	switch strings.ToLower(strings.TrimSpace(raw[0])) {
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_filter",
			"filter": "fresh",
			"reason": "expected 1, true, 0 or false",
		})
		return false, false
	}
}

// parseDueFilter reads the `due` filter. Only `now` is defined: it keeps tasks
// whose defer_date is absent or has arrived. Any other value is refused, because
// a filter that silently disappears returns every task.
func parseDueFilter(w http.ResponseWriter, query url.Values) (bool, bool) {
	raw, present := query["due"]
	if !present {
		return false, true
	}
	if strings.EqualFold(strings.TrimSpace(raw[0]), "now") {
		return true, true
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{
		"error":  "invalid_filter",
		"filter": "due",
		"reason": "the only supported value is now",
	})
	return false, false
}

func gatewaySecretMiddleware(secret string) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			provided := r.Header.Get("X-Gateway-Secret")
			if subtle.ConstantTimeCompare([]byte(provided), []byte(secret)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// registerFieldRoutes registers the field-clear route. It lives outside NewHandler
// so the constructor stays under the funlen limit.
func registerFieldRoutes(api *mux.Router, deps writeDeps) {
	api.Path("/tasks/{id}/fields/{key}").
		Methods(http.MethodDelete).
		HandlerFunc(handleDeleteField(deps))
}

// registerEntityWriteRoutes registers the goal/topic write routes (PATCH, approve,
// DELETE field). Kept out of NewHandler so the constructor stays under funlen.
func registerEntityWriteRoutes(api *mux.Router, deps writeDeps) {
	for kind, segment := range map[entityKind]string{kindGoal: "goals", kindTopic: "topics"} {
		k := kind
		base := "/" + segment + "/{id}"
		api.Path(base).Methods(http.MethodPatch).HandlerFunc(handlePatchEntity(deps, k))
		api.Path(base + "/approve").
			Methods(http.MethodPost).
			HandlerFunc(handleApproveEntity(deps, k))
		api.Path(base + "/fields/{key}").
			Methods(http.MethodDelete).
			HandlerFunc(handleDeleteEntityField(deps, k))
	}
}

// registerAPIRoutes registers every /api/v1 route. It lives outside NewHandler so
// the constructor stays under the funlen limit.
func registerAPIRoutes(
	api *mux.Router,
	deps writeDeps,
	index *vaultapi.Index,
	store storage.PageStorage,
	clock libtime.CurrentDateTime,
	links *vaultapi.LinkRegistry,
	refs gitrest.RefClient,
	changes []*stream.Hub,
) {
	cache := newListCache()
	api.Path("/tasks").
		Methods(http.MethodGet).
		HandlerFunc(handleListTasks(index, store, clock, cache))
	api.Path("/assignees").Methods(http.MethodGet).HandlerFunc(handleListAssignees(index))
	api.Path("/vaults").Methods(http.MethodGet).HandlerFunc(handleListVaults(index))
	api.Path("/tasks").Methods(http.MethodPost).HandlerFunc(handleCreateTask(deps))
	api.Path("/tasks/{id}").Methods(http.MethodGet).HandlerFunc(handleGetTaskDocument(deps))
	api.Path("/tasks/{id}").Methods(http.MethodPatch).HandlerFunc(handlePatchTask(deps))
	api.Path("/tasks/{id}/readdress").
		Methods(http.MethodPost).
		HandlerFunc(handleReaddressTask(deps))
	api.Path("/tasks/{id}/content").Methods(http.MethodPut).HandlerFunc(handlePutTaskContent(deps))
	api.Path("/tasks/{id}/answers").
		Methods(http.MethodPatch).
		HandlerFunc(handlePatchTaskAnswers(deps))
	api.Path("/tasks/{id}/phase").Methods(http.MethodPatch).HandlerFunc(handlePatchPhase(deps))
	api.Path("/tasks/{id}/status").Methods(http.MethodPatch).HandlerFunc(handlePatchStatus(deps))
	api.Path("/tasks/{id}/approve").Methods(http.MethodPost).HandlerFunc(handleApprove(deps))
	registerFieldRoutes(api, deps)
	api.Path("/merge").Methods(http.MethodPost).HandlerFunc(handleMerge(deps))
	// Decision Record pages are addressed by title and dedup key — the server
	// owns the `50 Knowledge Base/<date> - <title>.md` path — so a caller never
	// names a vault file path (Typed Vault REST API Design §14).
	api.Path("/decision-records").
		Methods(http.MethodPost).
		HandlerFunc(handleCreateDecisionRecord(deps))
	api.Path("/goals").Methods(http.MethodGet).HandlerFunc(handleListGoals(index))
	api.Path("/goals/{id}").Methods(http.MethodGet).HandlerFunc(handleGetGoal(deps))
	api.Path("/goals/{id}/content").Methods(http.MethodGet).HandlerFunc(handleGetGoalDocument(deps))
	api.Path("/topics").Methods(http.MethodGet).HandlerFunc(handleListTopics(index))
	api.Path("/objectives").Methods(http.MethodGet).HandlerFunc(handleListObjectives(deps))
	api.Path("/topics/{id}").Methods(http.MethodGet).HandlerFunc(handleGetTopic(deps))
	api.Path("/topics/{id}/content").
		Methods(http.MethodGet).
		HandlerFunc(handleGetTopicDocument(deps))
	api.Path("/decisions/{name}").Methods(http.MethodGet).HandlerFunc(handleGetDecision(deps))
	registerEntityWriteRoutes(api, deps)
	registerDailyNoteRoutes(api, deps)
	api.Path("/folders").Methods(http.MethodGet).HandlerFunc(handleFolders(PageDeps{Links: links}))
	registerClaimRoutes(api, ClaimDeps{Refs: refs, Clock: clock}, index)
	if deps.lock.Enabled && deps.lock.Client != nil {
		registerLockRoutes(api, deps)
	}
	registerPageRoutes(api, PageDeps{Links: links})
	if len(changes) > 0 && changes[0] != nil {
		api.Path("/events").Methods(http.MethodGet).HandlerFunc(handleEvents(changes[0]))
		api.Path("/events/seq").Methods(http.MethodGet).HandlerFunc(handleEventSeq(changes[0]))
	}
}
