// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
	"github.com/gorilla/mux"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
)

// LockErrorCode is the machine code of a vault-api lock error body. Relayed
// git-rest codes keep their own vocabulary verbatim and are not this type.
type LockErrorCode string

// Error codes vault-api produces on a lock route. Relayed git-rest codes keep
// their own vocabulary verbatim.
const (
	// ErrorCodeInvalidBody is the 400 code for an unusable request.
	ErrorCodeInvalidBody LockErrorCode = "INVALID_BODY"
	// ErrorCodeNotFound is the 404 code for an unknown task or a missing file.
	ErrorCodeNotFound LockErrorCode = "NOT_FOUND"
	// ErrorCodeLockUpstreamFailed is the 503 code for any upstream failure or
	// unexpected git-rest answer.
	ErrorCodeLockUpstreamFailed LockErrorCode = "LOCK_UPSTREAM_FAILED"
)

// LockDeps carries the task-file lock surface's dependencies: the git-rest lock
// client, the flag that decides whether the routes are registered at all, and
// the LOCK_TIMEOUT that bounds one take or release call.
type LockDeps struct {
	Client  gitrest.LockClient
	Enabled bool
	// Timeout is LOCK_TIMEOUT. Take and release extend the response write
	// deadline to Timeout plus lockWriteDeadlineMargin so a slow git-rest lock
	// push does not lose its answer to the server's 30 s WriteTimeout. Zero
	// leaves the server's own deadline in place.
	Timeout libtime.Duration
}

// lockWriteDeadlineMargin is added to LOCK_TIMEOUT when the lock take and
// release handlers extend the response write deadline. The server's default
// WriteTimeout is 30 s, shorter than LOCK_TIMEOUT (60 s default), so a lock call
// that uses its whole timeout would have its answer cut before the client can
// read it. The margin leaves room to write the JSON answer and keeps the
// deadline (65 s by default) inside the executor's 70 s lock-call timeout.
const lockWriteDeadlineMargin = libtime.Duration(5 * time.Second)

// extendLockWriteDeadline sets the response write deadline to now + LOCK_TIMEOUT
// + margin for this response only, with now read from the injected clock. A
// writer that cannot carry a deadline (httptest.ResponseRecorder) or a handler
// with no Timeout wired is left alone; a wrapper in the response chain must
// implement Unwrap() http.ResponseWriter for ResponseController to reach the
// server's writer.
func extendLockWriteDeadline(
	w http.ResponseWriter,
	clock libtime.CurrentDateTimeGetter,
	timeout libtime.Duration,
) {
	if timeout.Duration() <= 0 {
		return
	}
	now := clock.Now().Time()
	_ = http.NewResponseController(w).SetWriteDeadline(
		now.Add(timeout.Duration() + lockWriteDeadlineMargin.Duration()),
	)
}

// lockRequest is the POST /api/v1/tasks/{id}/lock body. Its five fields are
// forwarded verbatim to git-rest's take route.
type lockRequest struct {
	LockCluster    string   `json:"lock_cluster"`
	LockJob        string   `json:"lock_job"`
	LockID         string   `json:"lock_id"`
	LockValidUntil string   `json:"lock_valid_until"`
	LockKeys       []string `json:"lock_keys"`
}

// lockTakeResponse is the POST /api/v1/tasks/{id}/lock success body.
type lockTakeResponse struct {
	TaskID         string `json:"task_id"`
	Path           string `json:"path"`
	LockID         string `json:"lock_id"`
	LockValidUntil string `json:"lock_valid_until"`
	Status         string `json:"status"`
	Phase          string `json:"phase"`
	HeadSHA        string `json:"head_sha"`
}

// lockCheckResponse is the GET /api/v1/tasks/{id}/lock success body.
type lockCheckResponse struct {
	TaskID         string `json:"task_id"`
	Path           string `json:"path"`
	LockID         string `json:"lock_id"`
	LockValidUntil string `json:"lock_valid_until"`
	LockJob        string `json:"lock_job"`
	Status         string `json:"status"`
	Phase          string `json:"phase"`
	HeadSHA        string `json:"head_sha"`
}

// lockReleaseResponse is the DELETE /api/v1/tasks/{id}/lock success body.
type lockReleaseResponse struct {
	TaskID  string `json:"task_id"`
	Path    string `json:"path"`
	HeadSHA string `json:"head_sha"`
}

// LockListResponse is the body of GET /api/v1/locks.
type LockListResponse struct {
	Items           []vaultapi.LockItem `json:"items"`
	Total           int                 `json:"total"`
	Vault           string              `json:"vault"`
	Head            string              `json:"head"`
	IndexAgeSeconds int64               `json:"index_age_seconds"`
	AsOf            string              `json:"as_of"`
}

// registerLockRoutes registers the task-file lock routes. They sit under the
// existing /api/v1 subrouter, so the gateway-secret middleware applies unchanged.
func registerLockRoutes(api *mux.Router, deps writeDeps) {
	api.Path("/tasks/{id}/lock").Methods(http.MethodPost).HandlerFunc(handleTakeLock(deps))
	api.Path("/tasks/{id}/lock").Methods(http.MethodGet).HandlerFunc(handleCheckLock(deps))
	api.Path("/tasks/{id}/lock").Methods(http.MethodDelete).HandlerFunc(handleReleaseLock(deps))
	api.Path("/locks").Methods(http.MethodGet).HandlerFunc(handleListLocks(deps.index, deps.clock))
}

// handleListLocks serves GET /api/v1/locks from the primary index: no git-rest
// call, no per-request disk read and no query parameters.
func handleListLocks(
	index *vaultapi.Index,
	clock libtime.CurrentDateTime,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		now := clock.Now().Time()
		items := index.LiveLocks(now)
		if items == nil {
			items = []vaultapi.LockItem{}
		}
		asOf := index.LastConfirmed()
		var age int64
		asOfString := ""
		if !asOf.IsZero() {
			age = int64(now.Sub(asOf).Seconds())
			if age < 0 {
				age = 0
			}
			asOfString = asOf.UTC().Format(time.RFC3339)
		}
		writeJSON(w, http.StatusOK, LockListResponse{
			Items:           items,
			Total:           len(items),
			Vault:           index.VaultName(),
			Head:            index.Head(),
			IndexAgeSeconds: age,
			AsOf:            asOfString,
		})
	}
}

// resolveLockTask resolves a task id through the primary index and accepts only
// a row that is a direct child of the tasks directory. An archived row under a
// subfolder would never be seen by git-rest's live-folder scan, so it is refused
// as not found rather than locking a path git-rest does not serve.
func resolveLockTask(
	index *vaultapi.Index,
	tasksDir string,
	id string,
) (vaultapi.TaskItem, bool) {
	item, found, _ := index.GetTask(id)
	if !found {
		return vaultapi.TaskItem{}, false
	}
	base := path.Base(item.Path)
	if base == "" || base == "." || base == ".." {
		return vaultapi.TaskItem{}, false
	}
	if path.Dir(item.Path) != strings.TrimSuffix(tasksDir, "/") {
		return vaultapi.TaskItem{}, false
	}
	return item, true
}

// writeLockError writes vault-api's structured error body for a lock route.
func writeLockError(w http.ResponseWriter, status int, code LockErrorCode, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    string(code),
			"message": message,
		},
	})
}

// lockRequestError names what is wrong with a take body, or "" when nothing is.
func lockRequestError(request lockRequest) string {
	switch {
	case request.LockCluster == "":
		return "lock_cluster is required"
	case request.LockJob == "":
		return "lock_job is required"
	case request.LockID == "":
		return "lock_id is required"
	case request.LockValidUntil == "":
		return "lock_valid_until is required"
	}
	if _, err := time.Parse(time.RFC3339, request.LockValidUntil); err != nil {
		return "lock_valid_until must be RFC3339"
	}
	if len(request.LockKeys) == 0 {
		return "lock_keys is required"
	}
	for _, key := range request.LockKeys {
		if key == "" {
			return "lock_keys entries must be non-empty"
		}
	}
	return ""
}

// handleTakeLock serves POST /api/v1/tasks/{id}/lock.
func handleTakeLock(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		extendLockWriteDeadline(w, deps.clock, deps.lock.Timeout)
		item, ok := resolveLockTask(deps.index, deps.tasksDir, mux.Vars(r)["id"])
		if !ok {
			writeLockError(w, http.StatusNotFound, ErrorCodeNotFound, "task not found")
			return
		}
		var request lockRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, claimBodyLimit))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			writeLockError(w, http.StatusBadRequest, ErrorCodeInvalidBody, err.Error())
			return
		}
		if message := lockRequestError(request); message != "" {
			writeLockError(w, http.StatusBadRequest, ErrorCodeInvalidBody, message)
			return
		}
		result, err := deps.lock.Client.TakeLock(r.Context(), item.Path, gitrest.LockRequest{
			LockCluster:    request.LockCluster,
			LockJob:        request.LockJob,
			LockID:         request.LockID,
			LockValidUntil: request.LockValidUntil,
			LockKeys:       request.LockKeys,
		})
		if err != nil {
			writeLockUpstreamError(r.Context(), w, err, "TakeLock")
			return
		}
		writeJSON(w, http.StatusOK, lockTakeResponse{
			TaskID:         item.ID,
			Path:           item.Path,
			LockID:         result.LockID,
			LockValidUntil: result.LockValidUntil,
			Status:         result.Status,
			Phase:          result.Phase,
			HeadSHA:        result.HeadSHA,
		})
	}
}

// handleCheckLock serves GET /api/v1/tasks/{id}/lock.
func handleCheckLock(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		item, ok := resolveLockTask(deps.index, deps.tasksDir, mux.Vars(r)["id"])
		if !ok {
			writeLockError(w, http.StatusNotFound, ErrorCodeNotFound, "task not found")
			return
		}
		state, err := deps.lock.Client.ReadLock(r.Context(), item.Path)
		if err != nil {
			writeLockUpstreamError(r.Context(), w, err, "ReadLock")
			return
		}
		writeJSON(w, http.StatusOK, lockCheckResponse{
			TaskID:         item.ID,
			Path:           item.Path,
			LockID:         state.LockID,
			LockValidUntil: state.LockValidUntil,
			LockJob:        state.LockJob,
			Status:         state.Status,
			Phase:          state.Phase,
			HeadSHA:        state.HeadSHA,
		})
	}
}

// handleReleaseLock serves DELETE /api/v1/tasks/{id}/lock?lock_id=<id>.
func handleReleaseLock(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		extendLockWriteDeadline(w, deps.clock, deps.lock.Timeout)
		item, ok := resolveLockTask(deps.index, deps.tasksDir, mux.Vars(r)["id"])
		if !ok {
			writeLockError(w, http.StatusNotFound, ErrorCodeNotFound, "task not found")
			return
		}
		lockID := r.URL.Query().Get("lock_id")
		if lockID == "" {
			writeLockError(w, http.StatusBadRequest, ErrorCodeInvalidBody, "lock_id is required")
			return
		}
		result, err := deps.lock.Client.ReleaseLock(r.Context(), item.Path, lockID)
		if err != nil {
			writeLockUpstreamError(r.Context(), w, err, "ReleaseLock")
			return
		}
		writeJSON(w, http.StatusOK, lockReleaseResponse{
			TaskID:  item.ID,
			Path:    item.Path,
			HeadSHA: result.HeadSHA,
		})
	}
}

// writeLockUpstreamError maps a git-rest failure onto the lock error vocabulary.
// A relayed refusal (409/422) keeps git-rest's status and raw body byte-for-byte;
// git-rest's 404 and 400 become vault-api's structured codes; everything else is
// 503 LOCK_UPSTREAM_FAILED with no lock data.
func writeLockUpstreamError(ctx context.Context, w http.ResponseWriter, err error, call string) {
	glog.Warningf("%v", errors.Wrapf(ctx, err, "%s: git-rest lock call failed", call))
	var lockErr *gitrest.LockError
	if stderrors.As(err, &lockErr) {
		switch lockErr.StatusCode {
		case http.StatusConflict, http.StatusUnprocessableEntity:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(lockErr.StatusCode)
			_, _ = w.Write(lockErr.Body)
			return
		case http.StatusNotFound:
			writeLockError(
				w,
				http.StatusNotFound,
				ErrorCodeNotFound,
				"task file not found at git-rest",
			)
			return
		case http.StatusBadRequest:
			writeLockError(
				w,
				http.StatusBadRequest,
				ErrorCodeInvalidBody,
				"git-rest rejected the lock request",
			)
			return
		}
	}
	writeLockError(
		w,
		http.StatusServiceUnavailable,
		ErrorCodeLockUpstreamFailed,
		"git-rest lock call failed",
	)
}
