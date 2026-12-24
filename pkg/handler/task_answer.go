// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/gorilla/mux"

	"github.com/bborbe/vault-api/pkg/rules"
)

// answerRequest is the body of PATCH /api/v1/tasks/{id}/answers. Answers is
// required and non-empty: an empty list asks for no change, and a route that
// answered 200 for one would hide a caller whose field name is wrong.
type answerRequest struct {
	Answers []openAnswer `json:"answers"`
}

// openAnswer is one answer in the request. Index is POSITIONAL — the item's
// 1-based ordinal among the Open Questions section's items, not the numeric list
// marker the file renders — which is the same index `vault-cli task answer
// --answer <index>=<text>` takes. Answer is the text to record.
type openAnswer struct {
	Index  int    `json:"index"`
	Answer string `json:"answer"`
}

// handlePatchTaskAnswers serves PATCH /api/v1/tasks/{id}/answers. It records
// answers into the task's `Open Questions` section and changes nothing else: the
// frontmatter and every other body line stay byte-for-byte as they were.
//
// It is a PATCH of the body rather than a PUT, because it names the items it
// changes instead of replacing the document. That distinction is what lets the
// route enforce the answer rules at all — `vault-cli task answer` refuses an
// index that names no question, a repeated index and an answer the one-line
// format cannot hold, and a wholesale body replace cannot see any of the three.
// vault-ui calls this instead of re-deriving those rules on its side, which is
// the point of [[vault-ui Reads and Writes Only Through vault-api, claude-wrapper
// and attention-controller]].
func handlePatchTaskAnswers(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request answerRequest
		if !decodeBodyLimited(w, r, &request, maxTaskBodyBytes) {
			return
		}
		if len(request.Answers) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid_body",
				"reason": "answers is required and must not be empty; send " +
					`{"answers": [{"index": 1, "answer": "..."}]}`,
			})
			return
		}
		document, ok := loadDocument(ctx, w, deps, mux.Vars(r)["id"], vaultParam(r))
		if !ok {
			return
		}
		body, ok := rawBody(string(document.raw))
		if !ok {
			// loadDocument parsed the frontmatter, so this cannot happen through
			// the route. Answering rather than falling through to a wholesale
			// replace keeps a future read path from silently rewriting the file.
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error":  "invalid_frontmatter",
				"reason": "the task has no frontmatter block to preserve",
				"path":   document.item.Path,
			})
			return
		}
		items, err := storage.ParseOpenQuestions(ctx, body)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error":  "parse_failed",
				"reason": err.Error(),
				"path":   document.item.Path,
			})
			return
		}
		answerByIndex, err := answersByIndex(ctx, document.item.Title, request.Answers, len(items))
		if err != nil {
			writeAnswerFailure(w, err, document.item.Path)
			return
		}
		lines := strings.Split(body, "\n")
		if err := applyAnswers(ctx, lines, items, answerByIndex); err != nil {
			writeAnswerFailure(w, err, document.item.Path)
			return
		}
		replaced := replaceBody(string(document.raw), strings.Join(lines, "\n"))
		// The document's own writer, not the primary's: an answers write to a task
		// held by an attached vault must land in that vault's tree, or it would
		// overwrite a primary page with the same title.
		if document.writer == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":  "vault_write_unavailable",
				"reason": "this document was loaded for reading and has no writer",
				"vault":  document.vault,
				"path":   document.item.Path,
			})
			return
		}
		if refuseArchivedWrite(w, document) {
			return
		}
		if err := document.writer.WriteFile(ctx, document.item.Path, []byte(replaced)); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"error":  "git_rest_failed",
				"reason": err.Error(),
				"path":   document.item.Path,
			})
			return
		}
		document.raw = []byte(replaced)
		evictDocument(deps, document)
		writeJSON(w, http.StatusOK, document.view())
	}
}

// writeAnswerFailure answers a validation failure. A cancellation is reported as
// its own error rather than as a refusal, because it is not a verdict on the
// caller's input: the request was abandoned and nothing was written either way.
func writeAnswerFailure(w http.ResponseWriter, err error, path string) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "cancelled",
			"reason": err.Error(),
			"path":   path,
		})
		return
	}
	writeRefusalError(w, err, path)
}

// rawBody returns the markdown body exactly as it follows the frontmatter
// block's closing delimiter, with no line trimmed.
//
// It is deliberately not taskBody: that helper strips one leading newline
// because a change event's body must not start with one, and a rewriter that
// split its result and joined it back would silently drop that newline from the
// file. A writer owes every byte it did not mean to touch.
func rawBody(raw string) (string, bool) {
	end := frontmatterEnd(raw)
	if end < 0 {
		return "", false
	}
	return raw[end:], true
}

// answersByIndex validates the answers and collapses them into a map keyed by
// the question they address. The whole batch is validated before the file is
// touched, so a request carrying one good and one refused answer writes nothing —
// a caller is never left unable to tell which of its answers took effect.
//
// The three rules and their order mirror vault-cli's answerIndex
// (pkg/ops/task_answer.go), so the CLI and this route refuse the same input for
// the same reason.
func answersByIndex(
	ctx context.Context,
	taskName string,
	answers []openAnswer,
	itemCount int,
) (map[int]string, error) {
	answerByIndex := make(map[int]string, len(answers))
	for _, answer := range answers {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		if answer.Index < 1 || answer.Index > itemCount {
			return nil, rules.UnknownOpenQuestion(taskName, answer.Index, itemCount)
		}
		// An answer must survive being written and read back. Each of these
		// breaks that: a line break splits the answer across two lines (and a
		// fragment shaped like an ATX heading would inject a real one); the
		// delimiter is where the question ends; and `**` closes the emphasis the
		// answer is written inside.
		for _, bad := range []struct{ seq, why string }{
			{"\n", "a line break would split it across two lines"},
			{"\r", "a line break would split it across two lines"},
			{storage.AnswerDelimiter, "it is what separates a question from its answer"},
			{"**", "it would close the emphasis the answer is written in"},
		} {
			if !strings.Contains(answer.Answer, bad.seq) {
				continue
			}
			return nil, rules.UnrecordableAnswer(taskName, answer.Index, bad.seq, bad.why)
		}
		if _, duplicate := answerByIndex[answer.Index]; duplicate {
			return nil, rules.DuplicateAnswer(taskName, answer.Index)
		}
		answerByIndex[answer.Index] = answer.Answer
	}
	return answerByIndex, nil
}

// applyAnswers rewrites the answered items in place, leaving every other line
// untouched. Each item is addressed by the line the shared parse reported, so the
// index the caller named and the line this edits cannot drift apart. The item's
// own marker, indentation and line ending are preserved, and an existing
// ` → **…**` suffix is replaced rather than appended to, so answering twice is
// idempotent.
func applyAnswers(
	ctx context.Context,
	lines []string,
	items []storage.OpenQuestionItem,
	answerByIndex map[int]string,
) error {
	for _, item := range items {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		answer, answered := answerByIndex[item.Index]
		if !answered {
			continue
		}
		// A CRLF file leaves a trailing \r on the line; keep it so the rewritten
		// line does not become the only LF line in an otherwise-CRLF file.
		ending := ""
		if strings.HasSuffix(lines[item.Line], "\r") {
			ending = "\r"
		}
		lines[item.Line] = storage.FormatOpenQuestionItem(item, answer, ending)
	}
	return nil
}
