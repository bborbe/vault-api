// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/gorilla/mux"
)

// GoalDocument is one goal page read in full: the parsed frontmatter block and
// the markdown body after it. The listing serves the flat projection; this
// serves the page, which is what a caller that needs the goal's prose wants.
//
// The shape is deliberately not TaskDocument. A goal has no task_identifier to
// serve as `id` and no reopen semantics, and a caller that can mistake a list
// row for a content row is the failure this type exists to prevent.
type GoalDocument struct {
	Frontmatter map[string]any `json:"frontmatter"`
	Body        string         `json:"body"`
	// WikilinkTargets is every `[[target]]` name the frontmatter values carry,
	// deduplicated.
	WikilinkTargets []string `json:"wikilink_targets"`
}

// TopicDocument is one topic page read in full, plus the members its `## Goals`
// section declares.
//
// Members is served rather than left to the caller because the list projection's
// `goals` field is a different thing: it is populated for 1 of 37 topics, while
// every topic declares its membership in the body. A caller parsing that body
// itself is the client-side parse this typed surface exists to remove.
type TopicDocument struct {
	Frontmatter map[string]any `json:"frontmatter"`
	Body        string         `json:"body"`
	Members     []string       `json:"members"`
	// WikilinkTargets is every `[[target]]` name the frontmatter values carry,
	// deduplicated.
	WikilinkTargets []string `json:"wikilink_targets"`
}

// handleGetGoalDocument serves GET /api/v1/goals/{id}/content.
//
// The route is vault-addressed: `?vault=<name>` serves that vault's page. An
// unqualified id held by exactly one served vault still serves, while an id
// held by more than one vault is refused with a 409 naming the candidates
// rather than silently resolved to whichever vault the index reached first.
func handleGetGoalDocument(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := mux.Vars(r)["id"]
		vault := vaultParam(r)
		if vault != "" && !deps.index.HasVault(vault) {
			writeUnknownVault(w, vault)
			return
		}
		target, ok := contentVault(w, vault, deps.index.GoalVaults(id))
		if !ok {
			return
		}
		if target == "" {
			_, _, invalid := deps.index.GetGoal(id)
			writeMissingPage(w, invalid, id)
			return
		}
		item, cfg, invalid, found := deps.index.GetGoalInVault(target, id)
		if !found {
			writeMissingPage(w, invalid, id)
			return
		}
		frontmatter, body, ok := readPageDocument(
			r.Context(), w, deps, cfg.VaultPath, cfg.GoalsDir, item.Path,
		)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, GoalDocument{
			Frontmatter:     frontmatter,
			Body:            body,
			WikilinkTargets: frontmatterWikilinkTargets(frontmatter),
		})
	}
}

// handleGetTopicDocument serves GET /api/v1/topics/{id}/content on the same
// vault-addressed terms as handleGetGoalDocument.
func handleGetTopicDocument(deps writeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := mux.Vars(r)["id"]
		vault := vaultParam(r)
		if vault != "" && !deps.index.HasVault(vault) {
			writeUnknownVault(w, vault)
			return
		}
		target, ok := contentVault(w, vault, deps.index.TopicVaults(id))
		if !ok {
			return
		}
		if target == "" {
			writeMissingPage(w, "", id)
			return
		}
		item, cfg, found := deps.index.GetTopicInVault(target, id)
		if !found {
			writeMissingPage(w, "", id)
			return
		}
		frontmatter, body, ok := readPageDocument(
			r.Context(), w, deps, cfg.VaultPath, cfg.TopicsDir, item.Path,
		)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, TopicDocument{
			Frontmatter:     frontmatter,
			Body:            body,
			Members:         declaredMembers(body),
			WikilinkTargets: frontmatterWikilinkTargets(frontmatter),
		})
	}
}

// contentVault picks the vault a /content read addresses and answers the
// request itself when the choice cannot be made.
//
// A named vault is served as given (the caller has already checked it is one
// this instance serves). An unqualified read resolves to the single vault that
// holds the id, so an existing caller whose id is unique keeps working
// unchanged; an id held by more than one vault is refused with a 409 naming
// every candidate rather than a silent pick. An empty target with ok true means
// no served vault holds the id, and the caller answers not_found.
func contentVault(w http.ResponseWriter, vault string, candidates []string) (string, bool) {
	if vault != "" {
		return vault, true
	}
	switch len(candidates) {
	case 0:
		return "", true
	case 1:
		return candidates[0], true
	default:
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  "ambiguous_name",
			"vaults": candidates,
		})
		return "", false
	}
}

// writeUnknownVault answers a ?vault= name this instance does not serve. It is
// refused rather than falling back to the primary: a typo that silently serves
// the primary reads exactly like the vault the caller meant.
func writeUnknownVault(w http.ResponseWriter, vault string) {
	writeJSON(w, http.StatusNotFound, map[string]string{
		"error": "unknown_vault",
		"vault": vault,
	})
}

// writeMissingPage answers a goal or topic that the index does not hold. An
// invalid-frontmatter id is distinguished from an absent one for the same
// reason the task route distinguishes them: 422 tells the caller the page exists
// and is broken, 404 tells it the id is unknown, and collapsing the two hides a
// corrupt page behind a miss.
func writeMissingPage(w http.ResponseWriter, invalid string, id string) {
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

// readPageDocument reads one goal or topic page and returns its parsed
// frontmatter and body.
//
// The read goes through the page storage rather than the filesystem, so it
// increments vault_api_file_reads_total{kind="page_read"} like every other
// document read — that counter is what a verification run discriminates on.
// vaultPath is the tree the page lives in: the primary's for an unqualified
// primary read, an attached vault's for a vault-qualified one.
func readPageDocument(
	ctx context.Context,
	w http.ResponseWriter,
	deps writeDeps,
	vaultPath string,
	dir string,
	path string,
) (map[string]any, string, bool) {
	page, err := deps.store.ReadPage(ctx, vaultPath, dir, pageBaseName(path))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  "read_failed",
			"reason": err.Error(),
			"path":   path,
		})
		return nil, "", false
	}
	raw := []byte(string(page.Content))
	frontmatter, err := storage.ParseFrontmatterMap(ctx, raw)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":  "invalid_frontmatter",
			"reason": err.Error(),
			"path":   path,
		})
		return nil, "", false
	}
	return frontmatter, pageBody(string(raw)), true
}

// pageBaseName reduces an indexed page path to the bare name ReadPage takes.
//
// The index supplies the path; the storage layer keys on the file's base name.
// Deriving the name from the path rather than from the item's Title is
// deliberate — a title is display text and need not equal the filename, so
// keying on it would read the wrong file the first time a page is renamed.
func pageBaseName(path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".md")
}

var (
	goalsSectionRe = regexp.MustCompile(`(?m)^## Goals\s*$`)
	goalsItemRe    = regexp.MustCompile(`^\s*-\s+(.+)$`)
	checkboxLineRe = regexp.MustCompile(`^\s*-\s*\[[ xX/]\]`)
	wikilinkHeadRe = regexp.MustCompile(`^\[\[(.+?)\]\]`)
)

// declaredMembers returns the members a topic page's `## Goals` section
// declares.
//
// Three shapes are written in practice and all three declare members:
//
//   - a wikilink bullet, `- [[Goal Name]] — description`, whose member is the
//     link target;
//   - a plain-scalar bullet, `- Goal Name (vault) — description`, whose member
//     is the text before the description separator;
//   - a nested bullet under either, which declares a task directly rather than
//     through a goal, because a cross-vault wikilink resolves nowhere.
//
// A `###` sub-heading does not end the section; the next `##` or `#` does. A
// checkbox line is not a member — a `## Goals` section carrying one is
// declaring work, not membership. A struck-through wikilink is retired and is
// skipped for the same reason the sweep gate skips it.
//
// No `## Goals` section yields an empty list rather than an error: a topic that
// declares nothing is a topic with no members, not a broken read.
func declaredMembers(body string) []string {
	loc := goalsSectionRe.FindStringIndex(body)
	if loc == nil {
		return []string{}
	}
	section := body[loc[1]:]
	for _, terminator := range []string{"\n## ", "\n# "} {
		if idx := strings.Index(section, terminator); idx >= 0 {
			section = section[:idx]
		}
	}
	members := make([]string, 0)
	for _, line := range strings.Split(section, "\n") {
		if checkboxLineRe.MatchString(line) {
			continue
		}
		hit := goalsItemRe.FindStringSubmatch(line)
		if hit == nil {
			continue
		}
		if name := memberName(hit[1]); name != "" {
			members = append(members, name)
		}
	}
	return members
}

// memberName reduces one bullet's text to the member it declares.
func memberName(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "~~") {
		return ""
	}
	if hit := wikilinkHeadRe.FindStringSubmatch(text); hit != nil {
		return strings.TrimSpace(hit[1])
	}
	if idx := strings.Index(text, " — "); idx >= 0 {
		text = text[:idx]
	}
	return strings.TrimSpace(text)
}
