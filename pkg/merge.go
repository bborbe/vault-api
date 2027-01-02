// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Side is one side of a three-way merge: the file's content at that side plus
// the committer time of the commit that produced it. The time is what breaks a
// same-key tie under the last-writer-wins rule.
type Side struct {
	Content       []byte
	CommitterTime time.Time
}

// MergeReason names why a file could not be resolved. The empty value means the
// merge succeeded.
type MergeReason string

const (
	// ReasonUnparsable names a side whose frontmatter does not parse.
	ReasonUnparsable MergeReason = "frontmatter does not parse"
	// ReasonBodyConflict names a body both sides changed in a way no rule can
	// merge: a rewrite, a deletion, or a mid-body edit. Two appends after a
	// common base merge instead, and do not reach this reason.
	ReasonBodyConflict MergeReason = "body conflict outside the frontmatter"
	// ReasonLifecycle names status/phase edits that are not a legal transition.
	ReasonLifecycle MergeReason = "lifecycle fields are not a legal transition"
	// ReasonCounter names a counter field that is not an integer on both sides.
	ReasonCounter MergeReason = "a counter field is not an integer"
	// ReasonListConflict names a list one side deleted while the other changed
	// it: neither the union nor the deletion is right without a human.
	ReasonListConflict MergeReason = "a list was deleted on one side and changed on the other"
	// ReasonRenderFailed names a merge that resolved but could not be encoded.
	ReasonRenderFailed MergeReason = "merged frontmatter could not be rendered"
)

// MergeResult is the outcome of resolving a diverged file. Content is the file
// to write when Quarantine is false. When Quarantine is true, Content is empty
// and Reason names why no rule could resolve the file.
type MergeResult struct {
	Content    []byte
	Quarantine bool
	Reason     MergeReason
}

// MergeFile resolves a three-way merge of one vault file.
//
// The merge is per frontmatter key, never per line: a key edited on one side
// only is kept, and a key edited on both sides follows the rule its field class
// names. A body only one side changed, or both sides changed identically, is
// taken as-is. A body both sides changed differently is kept only when both
// changes are appends after a common base: the two appended sections are
// concatenated, ordered by committer time so the result does not depend on which
// side the caller calls "ours". A rewrite, a deletion or a mid-body edit
// quarantines, because concatenating two writers' rival prose produces a file
// neither of them wrote.
//
// This function performs no I/O. The pull path supplies the three sides and
// writes the merged bytes through whatever write path it owns.
//
// Named for the operation rather than as NewMergeResult: it is not a
// constructor. It takes no context and returns no error for the same reason it
// does no I/O — an unparsable side, an illegal lifecycle pair and a body
// conflict are outcomes of the merge, reported as Quarantine with a Reason, not
// failures of it.
func MergeFile(base, ours, theirs Side) MergeResult {
	baseFile, ok := parseFile(base.Content)
	if !ok {
		return MergeResult{Quarantine: true, Reason: ReasonUnparsable}
	}
	oursFile, ok := parseFile(ours.Content)
	if !ok {
		return MergeResult{Quarantine: true, Reason: ReasonUnparsable}
	}
	theirsFile, ok := parseFile(theirs.Content)
	if !ok {
		return MergeResult{Quarantine: true, Reason: ReasonUnparsable}
	}

	merged, keys, reason := mergeKeys(baseFile, oursFile, theirsFile, ours, theirs)
	if reason != "" {
		return MergeResult{Quarantine: true, Reason: reason}
	}

	body, ok := mergeBody(
		baseFile.body,
		oursFile.body,
		theirsFile.body,
		ours.CommitterTime,
		theirs.CommitterTime,
	)
	if !ok {
		return MergeResult{Quarantine: true, Reason: ReasonBodyConflict}
	}

	content, ok := render(merged, keys, body)
	if !ok {
		return MergeResult{Quarantine: true, Reason: ReasonRenderFailed}
	}
	return MergeResult{Content: content}
}

// file is one side of the merge, split into its frontmatter keys and its body.
type file struct {
	values map[string]*yaml.Node
	order  []string
	body   string
}

// parseFile splits a vault file into frontmatter and body. A file with no
// frontmatter block parses to an empty key set and a body holding the whole
// content, so a body-only file merges as a pure body comparison.
//
// CRLF line endings are normalised to LF first: a CRLF file would otherwise
// never match the `---\n` marker and its whole frontmatter would be treated as
// body text.
func parseFile(content []byte) (*file, bool) {
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return &file{values: map[string]*yaml.Node{}, body: text}, true
	}
	rest := text[len("---\n"):]

	// An empty frontmatter block (`---\n---\nbody`) has no closing newline to
	// cut on, so it is matched before the general split.
	if strings.HasPrefix(rest, "---\n") {
		return &file{values: map[string]*yaml.Node{}, body: rest[len("---\n"):]}, true
	}

	header, body, found := strings.Cut(rest, "\n---")
	if !found {
		return nil, false
	}
	body = strings.TrimPrefix(body, "\n")

	var document yaml.Node
	if err := yaml.Unmarshal([]byte(header), &document); err != nil {
		return nil, false
	}
	result := &file{values: map[string]*yaml.Node{}, body: body}
	if len(document.Content) == 0 {
		return result, true
	}
	mapping := document.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return nil, false
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		if _, exists := result.values[key]; !exists {
			result.order = append(result.order, key)
		}
		result.values[key] = mapping.Content[i+1]
	}
	return result, true
}

// mergeKeys resolves every frontmatter key. A non-empty reason means no rule
// could resolve the file and the caller must quarantine with that reason.
func mergeKeys(
	base, ours, theirs *file,
	oursSide, theirsSide Side,
) (map[string]*yaml.Node, []string, MergeReason) {
	keys := keyOrder(base, ours, theirs)
	merged := make(map[string]*yaml.Node, len(keys))
	kept := make([]string, 0, len(keys))

	for _, key := range keys {
		if key == sessionHostKey &&
			!equalNodes(ours.values[sessionIDKey], theirs.values[sessionIDKey]) {
			if value := mergedSessionHost(base, ours, theirs, oursSide, theirsSide); value != nil {
				merged[key] = value
				kept = append(kept, key)
			}
			continue
		}
		value, keep, reason := mergeKey(
			key,
			base.values[key],
			ours.values[key],
			theirs.values[key],
			oursSide,
			theirsSide,
		)
		if reason != "" {
			return nil, nil, reason
		}
		if !keep {
			continue
		}
		merged[key] = value
		kept = append(kept, key)
	}
	return merged, kept, ""
}

const (
	sessionIDKey   = "claude_session_id"
	sessionHostKey = "claude_session_host"
)

// mergedSessionHost resolves claude_session_host when the sides name different
// sessions. The host describes the session, so it comes from the side whose id the
// merge keeps, including that side having none. Resolving the two keys on their own
// could pair one side's id with the other side's host.
func mergedSessionHost(base, ours, theirs *file, oursSide, theirsSide Side) *yaml.Node {
	id, _, _ := mergeKey(
		sessionIDKey,
		base.values[sessionIDKey],
		ours.values[sessionIDKey],
		theirs.values[sessionIDKey],
		oursSide,
		theirsSide,
	)
	if equalNodes(id, ours.values[sessionIDKey]) {
		return ours.values[sessionHostKey]
	}
	return theirs.values[sessionHostKey]
}

// mergeKey resolves one key. keep is false when the key is absent from the
// merged file — either both sides deleted it, or the winning side deleted it.
// A nil node is never returned with keep true: render would hand it to the
// yaml encoder, which dereferences it and panics.
func mergeKey(
	key string,
	base, ours, theirs *yaml.Node,
	oursSide, theirsSide Side,
) (value *yaml.Node, keep bool, reason MergeReason) {
	switch {
	case equalNodes(ours, theirs):
		return ours, ours != nil, ""
	case equalNodes(theirs, base):
		return ours, ours != nil, ""
	case equalNodes(ours, base):
		return theirs, theirs != nil, ""
	}

	// Both sides changed the key differently. metrics_sessions is matched
	// before the counter rule: it shares the metrics_ prefix but holds a list,
	// so the integer max would quarantine it.
	switch {
	case key == "metrics_sessions":
		return concatList(ours, theirs)
	case isCounterKey(key):
		return maxCounter(ours, theirs)
	case isLifecycleKey(key):
		return lifecycleValue(key, base, ours, theirs)
	case isAppendOnlyListKey(key):
		return unionList(ours, theirs)
	default:
		if theirsSide.CommitterTime.After(oursSide.CommitterTime) {
			return theirs, theirs != nil, ""
		}
		return ours, ours != nil, ""
	}
}

// keyOrder lists every key across the three sides: base order first, then keys
// each side added, so a re-emitted file keeps its familiar shape.
func keyOrder(base, ours, theirs *file) []string {
	seen := map[string]bool{}
	keys := make([]string, 0, len(base.order)+len(ours.order)+len(theirs.order))
	for _, side := range []*file{base, ours, theirs} {
		for _, key := range side.order {
			if seen[key] {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
}

func isCounterKey(key string) bool {
	return key == "trigger_count" || key == "retry_count" || strings.HasPrefix(key, "metrics_")
}

func isLifecycleKey(key string) bool {
	return key == "status" || key == "phase"
}

func isAppendOnlyListKey(key string) bool {
	return key == "goals" || key == "themes" || key == "blocked_by"
}

// maxCounter keeps the larger integer of the two sides.
func maxCounter(ours, theirs *yaml.Node) (*yaml.Node, bool, MergeReason) {
	oursValue, oursOK := intValue(ours)
	theirsValue, theirsOK := intValue(theirs)
	if !oursOK || !theirsOK {
		return nil, false, ReasonCounter
	}
	if theirsValue > oursValue {
		return theirs, true, ""
	}
	return ours, true, ""
}

// lifecycleValue accepts a side only when it is a legal successor of the base
// value and the other side is not. Two different legal successors, or none,
// quarantine: the transition graph cannot pick between them.
func lifecycleValue(key string, base, ours, theirs *yaml.Node) (*yaml.Node, bool, MergeReason) {
	baseValue := scalarValue(base)
	oursLegal := isLegalTransition(key, baseValue, scalarValue(ours))
	theirsLegal := isLegalTransition(key, baseValue, scalarValue(theirs))

	switch {
	case oursLegal && !theirsLegal:
		return ours, true, ""
	case theirsLegal && !oursLegal:
		return theirs, true, ""
	default:
		return nil, false, ReasonLifecycle
	}
}

// isLegalTransition reports whether to is a legal successor of from.
func isLegalTransition(key, from, to string) bool {
	if from == to {
		return true
	}
	successors := map[string]map[string]map[string]bool{
		"status": {
			"backlog":     {"next": true, "in_progress": true},
			"next":        {"in_progress": true, "hold": true, "aborted": true},
			"in_progress": {"completed": true, "aborted": true, "hold": true},
			"hold":        {"in_progress": true, "aborted": true},
		},
		"phase": {
			"todo":         {"planning": true},
			"planning":     {"execution": true},
			"execution":    {"ai_review": true},
			"ai_review":    {"human_review": true},
			"human_review": {"done": true},
		},
	}
	allowed, known := successors[key]
	if !known {
		return false
	}
	return allowed[from][to]
}

// unionList appends theirs after ours, dropping duplicates and keeping order.
// A side that deleted the key while the other changed it quarantines: neither
// the union nor the deletion is right without a human.
func unionList(ours, theirs *yaml.Node) (*yaml.Node, bool, MergeReason) {
	oursItems, oursOK := listValue(ours)
	theirsItems, theirsOK := listValue(theirs)
	if !oursOK || !theirsOK {
		return nil, false, ReasonListConflict
	}
	seen := map[string]bool{}
	result := make([]string, 0, len(oursItems)+len(theirsItems))
	for _, item := range append(append([]string{}, oursItems...), theirsItems...) {
		if seen[item] {
			continue
		}
		seen[item] = true
		result = append(result, item)
	}
	return stringListNode(result), true, ""
}

// concatList appends theirs after ours, keeping duplicates: metrics_sessions
// records every session that touched the task, so a union would drop history.
func concatList(ours, theirs *yaml.Node) (*yaml.Node, bool, MergeReason) {
	oursItems, oursOK := listValue(ours)
	theirsItems, theirsOK := listValue(theirs)
	if !oursOK || !theirsOK {
		return nil, false, ReasonListConflict
	}
	return stringListNode(append(append([]string{}, oursItems...), theirsItems...)), true, ""
}

// mergeBody merges the three body strings. A body only one side changed, or both
// sides changed identically, is taken as-is.
//
// When both sides changed it differently, the change is kept only if it is an
// append after a common base: base must be a prefix of both sides, and the two
// appended suffixes are concatenated. They are ordered by committer time — not by
// which side the caller calls "ours" — so two nodes merging the same divergence
// in opposite orientation produce byte-identical output rather than mirror images
// that re-quarantine on the next sync. Equal times are broken by the suffix
// bytes, ascending, so the order stays total.
//
// If one suffix is a prefix of the other, the longer side wins outright: two
// nodes appending the same section must not write it twice.
//
// Everything else quarantines. That includes a rewrite, a deletion, and a
// mid-body edit: concatenating two writers' rival prose produces a file neither
// of them wrote, and a body-level contradiction is a human decision.
//
// An empty base quarantines. The prefix test would otherwise be vacuous — every
// pair of bodies looks like two appends — and an absent base means the file did
// not exist in the merge base, so two different bodies are an add/add rather
// than an append to common text. The one-sided cases still apply, so a side that
// added nothing is taken from the other.
// appendSuffix returns the part of side that follows base, and whether side is
// an append to base at all.
//
// A byte prefix is the strict case and is tried first. When that fails the two
// are compared line-for-line with blank lines and trailing spaces ignored,
// because the vault writer normalises blank lines between the merge base and a
// writer's own copy: the 2026-11-02 OpenClaw incident produced twenty bodies
// that differed from their base only by a blank line before "## Failure" and
// then appended a section. A byte comparison quarantined every one of them;
// they are appends, and this is the comparison that says so.
//
// Only blank lines and trailing whitespace are ignored. A side that removes,
// reorders or rewrites a line still fails the comparison, so a delete-vs-edit
// or a genuine rewrite continues to quarantine rather than resolving silently.
func appendSuffix(base, side string) (string, bool) {
	if suffix, ok := strings.CutPrefix(side, base); ok {
		return suffix, true
	}

	baseLines := strings.Split(base, "\n")
	sideLines := strings.Split(side, "\n")

	significant := func(lines []string) []string {
		out := make([]string, 0, len(lines))
		for _, line := range lines {
			if trimmed := strings.TrimRight(line, " \t\r"); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}

	baseSignificant := significant(baseLines)
	sideSignificant := significant(sideLines)
	if len(baseSignificant) == 0 || len(sideSignificant) < len(baseSignificant) {
		return "", false
	}
	for i := range baseSignificant {
		if baseSignificant[i] != sideSignificant[i] {
			return "", false
		}
	}

	// Cut after the side line holding base's last significant line, so the
	// suffix keeps whatever blank lines the writer put between the two.
	seen := 0
	for i, line := range sideLines {
		if strings.TrimRight(line, " \t\r") == "" {
			continue
		}
		seen++
		if seen == len(baseSignificant) {
			return strings.Join(sideLines[i+1:], "\n"), true
		}
	}
	return "", false
}

func mergeBody(base, ours, theirs string, oursTime, theirsTime time.Time) (string, bool) {
	switch {
	case ours == theirs:
		return ours, true
	case ours == base:
		return theirs, true
	case theirs == base:
		return ours, true
	}

	// An empty base makes the prefix test vacuous: every pair of bodies would
	// look like two appends. An absent base means the file did not exist in the
	// merge base, so an add/add is a human decision, not an append to something
	// neither writer saw. The one-sided cases above still apply, so a side that
	// added nothing is taken from the other.
	if base == "" {
		return "", false
	}

	oursSuffix, oursOK := appendSuffix(base, ours)
	theirsSuffix, theirsOK := appendSuffix(base, theirs)
	if !oursOK || !theirsOK {
		// Not both appends after the same base. A delete-vs-edit lands here:
		// one side may be a prefix of the other, but base is not a prefix of
		// both, so the longer-side rule must not fire and resolve it silently.
		return "", false
	}

	switch {
	case strings.HasPrefix(theirsSuffix, oursSuffix):
		return theirs, true
	case strings.HasPrefix(oursSuffix, theirsSuffix):
		return ours, true
	}

	first, second := oursSuffix, theirsSuffix
	if theirsTime.Before(oursTime) || (theirsTime.Equal(oursTime) && theirsSuffix < oursSuffix) {
		first, second = theirsSuffix, oursSuffix
	}
	// A body need not end in a newline, and the suffixes are joined raw, so
	// without this separator two sections would fuse into one line. Ordering is
	// already fixed above, so the decision is orientation-independent.
	if !strings.HasSuffix(first, "\n") && !strings.HasPrefix(second, "\n") {
		first += "\n"
	}
	return base + first + second, true
}

// render rebuilds the file from the merged keys and body. ok is false when the
// frontmatter cannot be encoded, so the caller quarantines rather than writing
// a file whose frontmatter has been silently dropped.
func render(values map[string]*yaml.Node, keys []string, body string) ([]byte, bool) {
	if len(keys) == 0 {
		return []byte(body), true
	}
	mapping := &yaml.Node{Kind: yaml.MappingNode}
	for _, key := range keys {
		value := values[key]
		if value == nil {
			return nil, false
		}
		mapping.Content = append(mapping.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: key},
			value,
		)
	}
	encoded, err := yaml.Marshal(mapping)
	if err != nil {
		return nil, false
	}
	var builder strings.Builder
	builder.WriteString("---\n")
	builder.Write(encoded)
	builder.WriteString("---\n")
	builder.WriteString(body)
	return []byte(builder.String()), true
}

// equalNodes compares two nodes structurally. Comparing marshalled bytes would
// treat a quoting- or comment-only edit as a content change, and two distinct
// unmarshalable nodes as equal.
func equalNodes(left, right *yaml.Node) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if left.Kind != right.Kind || left.Tag != right.Tag || left.Value != right.Value {
		return false
	}
	if len(left.Content) != len(right.Content) {
		return false
	}
	for i := range left.Content {
		if !equalNodes(left.Content[i], right.Content[i]) {
			return false
		}
	}
	return true
}

func scalarValue(node *yaml.Node) string {
	if node == nil {
		return ""
	}
	return node.Value
}

func intValue(node *yaml.Node) (int, bool) {
	if node == nil {
		return 0, false
	}
	value, err := strconv.Atoi(strings.TrimSpace(node.Value))
	if err != nil {
		return 0, false
	}
	return value, true
}

func listValue(node *yaml.Node) ([]string, bool) {
	if node == nil || node.Kind != yaml.SequenceNode {
		return nil, false
	}
	items := make([]string, 0, len(node.Content))
	for _, item := range node.Content {
		items = append(items, item.Value)
	}
	return items, true
}

func stringListNode(items []string) *yaml.Node {
	node := &yaml.Node{Kind: yaml.SequenceNode}
	for _, item := range items {
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: item})
	}
	return node
}
