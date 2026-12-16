// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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
		if existing, ok := findDecisionRecordByDedupKey(ctx, deps, request.DedupKey); ok {
			writeJSON(w, http.StatusOK, decisionRecordCreateResponse{
				Path:    knowledgeBaseDir + "/" + existing + ".md",
				Created: false,
			})
			return
		}
		path := chooseDecisionRecordPath(deps, title)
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
func findDecisionRecordByDedupKey(
	ctx context.Context,
	deps writeDeps,
	dedupKey string,
) (string, bool) {
	key := strings.TrimSpace(dedupKey)
	if key == "" {
		return "", false
	}
	pages, err := deps.store.ListPages(ctx, deps.vaultPath, knowledgeBaseDir)
	if err != nil {
		return "", false
	}
	for _, page := range pages {
		if page.GetString("dedup_key") == key {
			return page.Name, true
		}
	}
	return "", false
}

// chooseDecisionRecordPath picks the vault-relative path for a new Decision
// Record, suffixing ` (2)`, ` (3)` … while the name is taken.
func chooseDecisionRecordPath(deps writeDeps, title string) string {
	date := deps.clock.Now().Time().Format("2006-01-02")
	base := date + " - " + sanitizeDecisionRecordFilename(title)
	path := filepath.ToSlash(filepath.Join(knowledgeBaseDir, base+".md"))
	for suffix := 2; decisionRecordFileExists(deps.vaultPath, path); suffix++ {
		path = filepath.ToSlash(
			filepath.Join(knowledgeBaseDir, fmt.Sprintf("%s (%d).md", base, suffix)),
		)
	}
	return path
}

// decisionRecordFileExists reports whether the vault-relative path names an
// existing file.
func decisionRecordFileExists(vaultPath, relative string) bool {
	info, err := os.Stat(filepath.Join(vaultPath, filepath.FromSlash(relative)))
	return err == nil && !info.IsDir()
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
