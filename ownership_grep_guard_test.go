// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// This file is the CI guard for the two ownership-grep patterns that apply to
// vault-api: PW (`wezterm cli`) and PS (state-root writes). It fails the build
// when a non-exempt file matches a pattern, so a new non-owner match cannot
// reopen the zero. vault-api owns the PF (frontmatter) pattern, so it carries
// no PF guard.
//
// The guard lives in a *_test.go file on purpose: the canonical EX exclusion
// set excludes *_test.go, so the guard's own pattern literals are never hits.
// Keep every pattern literal in this file.

const (
	ogPatternPW = `wezterm cli`
	ogPatternPS = `~/\.claude/state|\.claude/state|"\.claude", *"state"`
)

// ogPathspecs is the canonical extension set and EX exclusion set.
var ogPathspecs = []string{
	"*.go", "*.py", "*.sh", "*.ts", "*.tsx",
	":(exclude,glob)**/vendor/**",
	":(exclude,glob)**/node_modules/**",
	":(exclude,glob)**/.venv/**",
	":(exclude,glob)**/testdata/**",
	":(exclude,glob)**/e2e/**",
	":(exclude,glob)**/test/**",
	":(exclude,glob)**/tests/**",
	":(exclude,glob)**/*_test.go",
	":(exclude,glob)**/*_test.py",
	":(exclude,glob)**/test_*.py",
	":(exclude,glob)**/*.test.ts",
	":(exclude,glob)**/*.spec.ts",
}

// ogExemption is a permanent, path-keyed exemption.
type ogExemption struct {
	path string
}

// ogBaseline is a dated baseline entry: a non-exempt hit still present when the
// guard lands, naming the task that owns its removal.
type ogBaseline struct {
	path       string
	owner      string
	removeWhen string
}

// ogGuard is one pattern guard.
type ogGuard struct {
	pattern    string
	writeProbe bool
	// ownedFolders are the shared-state folders this repo owns; vault-api
	// owns none, so every resolved state write is a violation.
	ownedFolders []string
	exemptions   []ogExemption
	baseline     []ogBaseline
}

var ogGuards = []ogGuard{
	{pattern: ogPatternPW},
	{
		pattern:    ogPatternPS,
		writeProbe: true,
	},
}

type ogHit struct {
	path string
	line int
	text string
}

type ogViolation struct {
	guard  string
	path   string
	line   int
	text   string
	folder string
}

func ogGuardName(pattern string) string {
	switch pattern {
	case ogPatternPW:
		return "PW"
	default:
		return "PS"
	}
}

func ogAllowed(guard ogGuard, path string) bool {
	for _, exemption := range guard.exemptions {
		if exemption.path == path {
			return true
		}
	}
	for _, entry := range guard.baseline {
		if entry.path == path {
			return true
		}
	}
	return false
}

func ogOwned(guard ogGuard, folder string) bool {
	for _, owned := range guard.ownedFolders {
		if owned == folder {
			return true
		}
	}
	return false
}

func ogScanRepo(root string, guard ogGuard) ([]ogViolation, error) {
	hits, err := ogGrep(root, guard.pattern)
	if err != nil {
		return nil, err
	}
	if guard.writeProbe {
		return ogWriteViolations(root, guard, hits)
	}
	violations := make([]ogViolation, 0)
	for _, hit := range hits {
		if ogAllowed(guard, hit.path) {
			continue
		}
		violations = append(violations, ogViolation{
			guard: ogGuardName(guard.pattern),
			path:  hit.path,
			line:  hit.line,
			text:  hit.text,
		})
	}
	return violations, nil
}

func ogGrep(root, pattern string) ([]ogHit, error) {
	args := make([]string, 0, 6+len(ogPathspecs))
	args = append(args, "-C", root, "grep", "-nE", pattern, "--")
	args = append(args, ogPathspecs...)
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("git grep %q: %w", pattern, err)
	}
	return ogParseHits(string(out)), nil
}

func ogParseHits(output string) []ogHit {
	var hits []ogHit
	for _, line := range strings.Split(strings.TrimRight(output, "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		number, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		hits = append(hits, ogHit{path: parts[0], line: number, text: parts[2]})
	}
	return hits
}

func ogWriteViolations(root string, guard ogGuard, hits []ogHit) ([]ogViolation, error) {
	byPath := map[string][]ogHit{}
	var order []string
	for _, hit := range hits {
		if _, ok := byPath[hit.path]; !ok {
			order = append(order, hit.path)
		}
		byPath[hit.path] = append(byPath[hit.path], hit)
	}
	violations := make([]ogViolation, 0)
	for _, path := range order {
		if ogAllowed(guard, path) {
			continue
		}
		content, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		folders := ogStateWriteFolders(
			filepath.Join(root, filepath.Dir(path)), path, string(content),
		)
		for _, folder := range folders {
			if ogOwned(guard, folder) {
				continue
			}
			hit := byPath[path][0]
			violations = append(violations, ogViolation{
				guard:  "PS",
				path:   path,
				line:   hit.line,
				text:   hit.text,
				folder: folder,
			})
		}
	}
	return violations, nil
}

var (
	ogFolderInPath = regexp.MustCompile(`\.claude/state/([A-Za-z0-9_-]+)`)
	ogFolderInJoin = regexp.MustCompile(`"\.claude"\s*,\s*"state"\s*,\s*"([A-Za-z0-9_-]+)"`)
	ogStateRef     = regexp.MustCompile(ogPatternPS)
	ogGoWriteCall  = regexp.MustCompile(`\bos\.(MkdirAll|CreateTemp|Rename|WriteFile|Create)\(`)
	ogGoOpenFile   = regexp.MustCompile(`\bos\.OpenFile\(`)
	ogPyOpenCall   = regexp.MustCompile(`\bopen\(`)
	ogPyWriteMode  = regexp.MustCompile(`['"](?:w|a|wb|ab|x|xb)['"]`)
	ogTsWriteCall  = regexp.MustCompile(`\b(?:writeFileSync|writeFile|appendFileSync|appendFile)\(`)
	ogDotWrite     = regexp.MustCompile(`\.(?:WriteString|Write|write_text|write)\(`)
	ogIdentifier   = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

var ogKeywords = map[string]bool{
	"os": true, "fmt": true, "err": true, "nil": true, "true": true, "false": true,
	"func": true, "return": true, "var": true, "if": true, "else": true,
	"string": true, "int": true, "byte": true, "filepath": true, "strings": true,
	"strconv": true, "json": true, "context": true, "append": true, "make": true,
	"len": true, "open": true, "with": true, "as": true, "home": true,
	"defer": true, "range": true, "for": true, "new": true, "error": true,
	"bool": true, "uint": true, "uint32": true, "int64": true, "float64": true,
	"io": true, "bytes": true, "time": true, "regexp": true, "glog": true,
	"errors": true, "join": true, "args": true,
}

// ogStateWriteFolders classifies the write primitives in one file the PS grep
// named and resolves each to the shared-state folder it writes. A write
// whose target does not resolve to a state folder is not a write hit.
func ogStateWriteFolders(dir, path, content string) []string {
	ext := strings.ToLower(filepath.Ext(path))
	var folders []string
	seen := map[string]bool{}
	for _, expr := range ogWriteExprs(ext, content) {
		folder, ok := ogResolveFolder(expr, content, dir, 0, map[string]bool{})
		if !ok || seen[folder] {
			continue
		}
		seen[folder] = true
		folders = append(folders, folder)
	}
	return folders
}

// ogWriteExprs returns the path expressions of every write primitive in the
// file content, by extension. Calls are scanned over the whole content so a
// multi-line call is classified like a single-line one.
func ogWriteExprs(ext, content string) []string {
	var exprs []string
	switch ext {
	case ".go":
		exprs = ogGoWriteExprs(content)
	case ".py":
		exprs = ogPyWriteExprs(content)
	case ".ts", ".tsx":
		exprs = ogTsWriteExprs(content)
	}
	return append(exprs, ogDotWriteExprs(content)...)
}

// ogGoWriteExprs returns the path expressions of the Go write primitives in
// content.
func ogGoWriteExprs(content string) []string {
	var exprs []string
	for _, loc := range ogGoWriteCall.FindAllStringSubmatchIndex(content, -1) {
		name := content[loc[2]:loc[3]]
		exprs = append(exprs, ogPathArgs(name, ogCallArgs(content, loc[1]))...)
	}
	for _, loc := range ogGoOpenFile.FindAllStringIndex(content, -1) {
		args, call := ogCall(content, loc[1])
		if strings.Contains(call, "O_WRONLY") || strings.Contains(call, "O_CREATE") {
			exprs = append(exprs, ogPathArgs("OpenFile", args)...)
		}
	}
	return exprs
}

// ogPyWriteExprs returns the path expressions of the Python open() calls that
// write, in content.
func ogPyWriteExprs(content string) []string {
	var exprs []string
	for _, loc := range ogPyOpenCall.FindAllStringIndex(content, -1) {
		args, _ := ogCall(content, loc[1])
		if len(args) > 1 && ogPyWriteMode.MatchString(args[1]) {
			exprs = append(exprs, args[0])
		}
	}
	return exprs
}

// ogTsWriteExprs returns the path expressions of the TypeScript writeFile calls
// in content.
func ogTsWriteExprs(content string) []string {
	locs := ogTsWriteCall.FindAllStringIndex(content, -1)
	exprs := make([]string, 0, len(locs))
	for _, loc := range locs {
		exprs = append(exprs, ogPathArgs("writeFile", ogCallArgs(content, loc[1]))...)
	}
	return exprs
}

// ogDotWriteExprs returns the receivers of every dot-write call in content.
func ogDotWriteExprs(content string) []string {
	var exprs []string
	for _, line := range strings.Split(content, "\n") {
		for _, loc := range ogDotWrite.FindAllStringIndex(line, -1) {
			if receiver, ok := ogReceiver(line, loc[0]); ok {
				exprs = append(exprs, receiver)
			}
		}
	}
	return exprs
}

// ogPathArgs returns the path-bearing arguments of a write call: both
// arguments of Rename, and only the path argument of every other primitive —
// never the content argument.
func ogPathArgs(name string, args []string) []string {
	if len(args) == 0 {
		return nil
	}
	if name == "Rename" {
		return args
	}
	return args[:1]
}

func ogCallArgs(content string, open int) []string {
	args, _ := ogCall(content, open)
	return args
}

// ogCall returns the top-level arguments of the call whose opening parenthesis
// is at open, and the call's own text.
func ogCall(content string, open int) ([]string, string) {
	if open > len(content) {
		return nil, ""
	}
	scan := ogCallScan{content: content, open: open, start: open}
	for i := open; i < len(content); i++ {
		skip, call, done := scan.step(i)
		if done {
			return scan.args, call
		}
		i += skip
	}
	return scan.args, ""
}

// ogCallScan is the mutable state of one ogCall scan: the nesting depth, the
// string-literal state, the start offset of the argument being collected, and
// the arguments already collected.
type ogCallScan struct {
	content  string
	open     int
	start    int
	depth    int
	inString bool
	quote    byte
	args     []string
}

// step consumes the byte at i, returning how many following bytes to skip when
// the byte opens a string escape, and whether the call's closing parenthesis was
// reached, in which case call is the call's own text.
func (s *ogCallScan) step(i int) (skip int, call string, done bool) {
	c := s.content[i]
	if s.inString {
		return s.stepString(c), "", false
	}
	switch c {
	case '"', '\'', '`':
		s.inString = true
		s.quote = c
	case '(', '[', '{':
		s.depth++
	case ')', ']', '}':
		if s.depth == 0 {
			s.finishArg(i)
			return 0, s.content[s.open-1 : i+1], true
		}
		s.depth--
	case ',':
		if s.depth == 0 {
			s.args = append(s.args, strings.TrimSpace(s.content[s.start:i]))
			s.start = i + 1
		}
	}
	return 0, "", false
}

// stepString advances the string-literal state for one byte, returning 1 when
// the byte escapes the next one.
func (s *ogCallScan) stepString(c byte) int {
	if c == '\\' && s.quote != '`' {
		return 1
	}
	if c == s.quote {
		s.inString = false
	}
	return 0
}

// finishArg appends the argument that ends at i when it is not empty.
func (s *ogCallScan) finishArg(i int) {
	if arg := strings.TrimSpace(s.content[s.start:i]); arg != "" {
		s.args = append(s.args, arg)
	}
}

func ogReceiver(line string, dot int) (string, bool) {
	if dot <= 0 {
		return "", false
	}
	end := dot
	start := dot
	for start > 0 {
		c := line[start-1]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '.' {
			start--
			continue
		}
		break
	}
	expr := strings.TrimSuffix(line[start:end], ".")
	if expr == "" || strings.HasSuffix(expr, ".") || strings.Contains(expr, "(") {
		return "", false
	}
	return expr, true
}

func ogResolveFolder(expr, content, dir string, depth int, seen map[string]bool) (string, bool) {
	if depth > 6 {
		return "", false
	}
	if folder, ok := ogFolderFromText(expr); ok {
		return folder, true
	}
	for _, token := range ogIdentifier.FindAllString(expr, -1) {
		if ogKeywords[token] || seen[token] {
			continue
		}
		seen[token] = true
		if folder, ok := ogResolveToken(token, content, dir, depth, seen); ok {
			return folder, true
		}
	}
	return "", false
}

func ogFolderFromText(text string) (string, bool) {
	if match := ogFolderInPath.FindStringSubmatch(text); len(match) == 2 {
		return match[1], true
	}
	if match := ogFolderInJoin.FindStringSubmatch(text); len(match) == 2 {
		return match[1], true
	}
	if ogStateRef.MatchString(text) {
		return "", true
	}
	return "", false
}

func ogResolveToken(token, content, dir string, depth int, seen map[string]bool) (string, bool) {
	if folder, ok := ogResolveAssignment(token, content, dir, depth, seen); ok {
		return folder, true
	}
	return ogResolveFunction(token, content, dir, depth, seen)
}

func ogResolveAssignment(
	token, content, dir string,
	depth int,
	seen map[string]bool,
) (string, bool) {
	quoted := regexp.QuoteMeta(token)
	patterns := []string{
		`(?m)^[ \t]*(?:var\s+|const\s+)?` + quoted + `\s*(?::=|=)\s*(.+)$`,
		`(?m)^[ \t]*` + quoted + `:\s*(.+?),?$`,
	}
	for _, pattern := range patterns {
		re := regexp.MustCompile(pattern)
		for _, match := range re.FindAllStringSubmatch(content, -1) {
			rhs := strings.TrimSpace(match[1])
			if folder, ok := ogResolveFolder(rhs, content, dir, depth+1, seen); ok {
				return folder, true
			}
		}
	}
	return "", false
}

func ogResolveFunction(token, content, dir string, depth int, seen map[string]bool) (string, bool) {
	if body, ok := ogFuncBody(content, token); ok {
		if folder, ok := ogResolveFolder(body, content, dir, depth+1, seen); ok {
			return folder, true
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		text := string(raw)
		if body, ok := ogFuncBody(text, token); ok {
			if folder, ok := ogResolveFolder(body, text, dir, depth+1, seen); ok {
				return folder, true
			}
		}
	}
	return "", false
}

func ogFuncBody(content, name string) (string, bool) {
	re := regexp.MustCompile(
		`(?m)^func\s+(?:\([^)]*\)\s*)?` + regexp.QuoteMeta(name) + `\s*\(`,
	)
	loc := re.FindStringIndex(content)
	if loc == nil {
		return "", false
	}
	offset := strings.Index(content[loc[1]-1:], "{")
	if offset < 0 {
		return "", false
	}
	open := loc[1] - 1 + offset
	depth := 0
	for i := open; i < len(content); i++ {
		switch content[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return content[loc[0] : i+1], true
			}
		}
	}
	return "", false
}

func ogFormatViolations(violations []ogViolation) string {
	lines := make([]string, 0, len(violations))
	for _, violation := range violations {
		lines = append(lines, fmt.Sprintf("%s %s:%d: %s%s",
			violation.guard, violation.path, violation.line,
			strings.TrimSpace(violation.text), ogFolderNote(violation.folder)))
	}
	return strings.Join(lines, "\n")
}

func ogFolderNote(folder string) string {
	if folder == "" {
		return ""
	}
	return " (writes state/" + folder + ")"
}

func ogRepoRoot() string {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return strings.TrimSpace(string(out))
}

func ogNewGitFixture() string {
	root := ginkgo.GinkgoT().TempDir()
	out, err := exec.Command("git", "init", "-q", root).CombinedOutput()
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), string(out))
	return root
}

func ogWrite(root, rel, content string) {
	path := filepath.Join(root, rel)
	gomega.Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(gomega.Succeed())
	gomega.Expect(os.WriteFile(path, []byte(content), 0o644)).To(gomega.Succeed())
}

func ogTrackAll(root string) {
	out, err := exec.Command("git", "-C", root, "add", "-A").CombinedOutput()
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), string(out))
}

var _ = ginkgo.Describe("ownership grep guard", func() {
	ginkgo.It("passes on the clean tree", func() {
		for _, guard := range ogGuards {
			violations, err := ogScanRepo(ogRepoRoot(), guard)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(violations).To(gomega.BeEmpty(), ogFormatViolations(violations))
		}
	})

	ginkgo.DescribeTable("fails on a planted match",
		func(guardIndex int, rel, content string) {
			root := ogNewGitFixture()
			ogWrite(root, rel, content)
			ogTrackAll(root)
			violations, err := ogScanRepo(root, ogGuards[guardIndex])
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(violations).NotTo(gomega.BeEmpty())
			gomega.Expect(violations[0].path).To(gomega.Equal(rel))
		},
		ginkgo.Entry("PW matches wezterm cli", 0, "pkg/planted.go",
			"package pkg\n\nvar x = \"wezterm cli\"\n"),
		ginkgo.Entry("PS matches a write to a state folder", 1, "pkg/planted.go",
			"package pkg\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n)\n\n"+
				"func plant(home string) error {\n"+
				"\treturn os.WriteFile(filepath.Join(home, \".claude\", \"state\", "+
				"\"attention\", \"x.json\"), []byte(\"{}\"), 0o600)\n}\n"),
	)

	ginkgo.It("passes a PS read-only reference to a state folder", func() {
		root := ogNewGitFixture()
		ogWrite(root, "pkg/reader.go",
			"package pkg\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n)\n\n"+
				"func read(home string) ([]byte, error) {\n"+
				"\treturn os.ReadFile(filepath.Join(home, \".claude\", \"state\", "+
				"\"attention\", \"x.json\"))\n}\n")
		ogTrackAll(root)
		violations, err := ogScanRepo(root, ogGuards[1])
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(violations).To(gomega.BeEmpty(), ogFormatViolations(violations))
	})

	ginkgo.It("passes a PW match in an excluded path", func() {
		root := ogNewGitFixture()
		ogWrite(root, "pkg/planted_test.go", "package pkg\n\nvar x = \"wezterm cli\"\n")
		ogWrite(root, "vendor/lib/x.go", "package lib\n\nvar x = \"wezterm cli\"\n")
		ogTrackAll(root)
		violations, err := ogScanRepo(root, ogGuards[0])
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(violations).To(gomega.BeEmpty(), ogFormatViolations(violations))
	})

	ginkgo.It("names an owning task and removal trigger on every baseline entry", func() {
		for _, guard := range ogGuards {
			for _, entry := range guard.baseline {
				gomega.Expect(entry.owner).NotTo(gomega.BeEmpty())
				gomega.Expect(entry.removeWhen).NotTo(gomega.BeEmpty())
			}
		}
	})
})
