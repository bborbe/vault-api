// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// knowledgeBaseDir is the vault directory Decision Record pages live in.
//
// ⚠️ A constant rather than a flag: every vault in the estate puts Decision
// Record pages in this one directory (the same constant attention-controller
// carried before the write moved here), and the route addresses the object by
// title and dedup key — never by a caller-supplied path (Typed Vault REST API
// Design §14).
const knowledgeBaseDir = "50 Knowledge Base"

// maxDecisionRecordBodyBytes caps a Decision Record create. The page carries
// the full decision block, so it is sized like a task body rather than a phase
// write.
const maxDecisionRecordBodyBytes = 4 * 1024 * 1024

// decisionRecordCreateRequest is the body of POST /api/v1/decision-records.
//
// Title names the page and the server owns the filename. DedupKey is the
// producer's key: a push carrying a key an existing page already records reuses
// that page instead of writing a second one. Content is the full markdown page
// (frontmatter included), written verbatim.
type decisionRecordCreateRequest struct {
	Title    string `json:"title"`
	DedupKey string `json:"dedup_key"`
	Content  string `json:"content"`
}

// decisionRecordCreateResponse is what POST /api/v1/decision-records answers.
type decisionRecordCreateResponse struct {
	Path    string `json:"path"`
	Created bool   `json:"created"`
}

// handleCreateDecisionRecord serves POST /api/v1/decision-records: create a
// Decision Record page, or reuse the page an existing dedup key already points
// at.
//
// ⚠️ Dedup compares the parsed frontmatter value for exact equality, never a
// substring, so a key `sun` cannot match a different key `sun-extra` and link
// the operator's `vault-cli decision ack` to the wrong page. The filename is
// `<date> - <sanitized title>.md` with a numeric suffix on collision — the shape
// the existing Decision Record pages carry.
//
// ⚠️ The dedup lookup, the collision choice and the write run under
// deps.decisionRecordMu, and every read goes through deps.store — the same
// vault view the index reads. A store error fails the request closed rather
// than falling through to a write: a lookup that could not answer must never
// produce a duplicate page.
func handleCreateDecisionRecord(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request decisionRecordCreateRequest
		if !decodeBodyLimited(w, r, &request, maxDecisionRecordBodyBytes) {
			return
		}
		title := strings.TrimSpace(request.Title)
		if title == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid_title",
			})
			return
		}
		if strings.TrimSpace(request.Content) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid_content",
			})
			return
		}

		deps.decisionRecordMu.Lock()
		defer deps.decisionRecordMu.Unlock()

		existing, found, err := findDecisionRecordByDedupKey(ctx, deps, request.DedupKey)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error":  "read_failed",
				"reason": err.Error(),
			})
			return
		}
		if found {
			writeJSON(w, http.StatusOK, decisionRecordCreateResponse{
				Path:    knowledgeBaseDir + "/" + existing + ".md",
				Created: false,
			})
			return
		}
		path, err := chooseDecisionRecordPath(ctx, deps, title)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error":  "read_failed",
				"reason": err.Error(),
			})
			return
		}
		if err := deps.writer.WriteFile(ctx, path, []byte(request.Content)); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"error":  "git_rest_failed",
				"reason": err.Error(),
				"path":   path,
			})
			return
		}
		writeJSON(w, http.StatusCreated, decisionRecordCreateResponse{
			Path:    path,
			Created: true,
		})
	}
}

// findDecisionRecordByDedupKey scans the knowledge base for a page whose
// frontmatter carries this exact dedup key, returning the page's filename stem.
// A store error is returned, never swallowed: the caller fails the request
// closed rather than risk a duplicate page.
func findDecisionRecordByDedupKey(
	ctx context.Context,
	deps writeDeps,
	dedupKey string,
) (string, bool, error) {
	key := strings.TrimSpace(dedupKey)
	if key == "" {
		return "", false, nil
	}
	pages, err := deps.store.ListPages(ctx, deps.vaultPath, knowledgeBaseDir)
	if err != nil {
		return "", false, err
	}
	for _, page := range pages {
		if page.GetString("dedup_key") == key {
			return page.Name, true, nil
		}
	}
	return "", false, nil
}

// chooseDecisionRecordPath picks the vault-relative path for a new Decision
// Record, suffixing ` (2)`, ` (3)` … while the name is taken. Occupancy is
// read through deps.store, the same view the dedup lookup reads.
func chooseDecisionRecordPath(
	ctx context.Context,
	deps writeDeps,
	title string,
) (string, error) {
	date := deps.clock.Now().Time().Format("2006-01-02")
	base := date + " - " + sanitizeDecisionRecordFilename(title)
	for suffix := 1; ; suffix++ {
		stem := base
		if suffix > 1 {
			stem = fmt.Sprintf("%s (%d)", base, suffix)
		}
		_, err := deps.store.ReadPage(ctx, deps.vaultPath, knowledgeBaseDir, stem)
		if err != nil {
			if vaultapi.IsNotFound(err) {
				return filepath.ToSlash(filepath.Join(knowledgeBaseDir, stem+".md")), nil
			}
			return "", err
		}
	}
}

// decisionRecordFilenameUnsafe matches every character a filename should not
// carry.
var decisionRecordFilenameUnsafe = regexp.MustCompile(`[\\/:*?"<>|\x00-\x1f]+`)

// sanitizeDecisionRecordFilename turns a title into a filename stem, collapsing
// runs of separators so a payload full of punctuation does not produce a ragged
// name.
func sanitizeDecisionRecordFilename(title string) string {
	name := decisionRecordFilenameUnsafe.ReplaceAllString(title, "-")
	name = strings.Join(strings.Fields(name), " ")
	name = strings.Trim(name, " .-")
	if name == "" {
		return "Untitled decision"
	}
	return name
}
