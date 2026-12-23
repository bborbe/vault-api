// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// linkFullWalkInterval bounds how often the link index walks the whole vault.
// Between walks Refresh applies git's changed set instead, stat-ing only the
// files that moved. The walk stays as a backstop for what the changed set cannot
// see (an ignored file, a page edited and reverted between refreshes).
const linkFullWalkInterval = 10 * time.Minute

// LinkIndex answers whole-vault page reads and backlinks without walking the
// vault on the request path.
//
// It holds three things: every page's name→relative-path so a wikilink target
// resolves, the link targets each page carries so a target's inbound set is a
// map lookup, and each file's size and modification time so a refresh re-reads
// only what changed. It deliberately holds no page body: a page read is one file
// read, and a vault of 22k pages stays a few tens of megabytes of strings rather
// than the 260 MB its bodies would cost.
//
// The index is per vault. A multi-vault instance holds one per vault in a
// LinkRegistry, which is what lets a caller name the vault it wants.
type LinkIndex struct {
	cfg Config

	// buildMu serialises builds so a burst of cold requests runs one walk, not
	// one per request.
	buildMu sync.Mutex

	mu      sync.RWMutex
	names   map[string]string
	files   map[string]fileLinks
	inbound map[string][]string
	built   bool

	// head is the commit the current files map was diffed from; lastWalk is when
	// the whole tree was last walked; seen is the set of paths the last
	// incremental refresh applied. All three are guarded by buildMu.
	head     string
	lastWalk time.Time
	seen     map[string]struct{}

	// readHook, when set, observes every page path Refresh actually reads and
	// parses. A refresh that reuses an unchanged entry does not call it. Nil in
	// production; tests set it to count per-entry re-reads. Guarded by buildMu.
	readHook func(rel string)
}

// linkSnapshot is the index's published state. The maps are replaced on each
// build, never mutated in place, so a reader may use one after the lock is
// released.
type linkSnapshot struct {
	names   map[string]string
	files   map[string]fileLinks
	inbound map[string][]string
	built   bool
}

// fileLinks is one indexed file: the size and modification time it was read at,
// and the page names its body links to.
type fileLinks struct {
	size    int64
	modTime int64
	targets []string
}

// PageContent is one page as a renderer needs it: the body, the vault-relative
// path of every wikilink target the body resolves, and the body of every page
// the body embeds. Links and embeds are resolved against the index, so a caller
// needs no second request and no local vault walk.
type PageContent struct {
	Vault   string            `json:"vault"`
	Path    string            `json:"path"`
	Name    string            `json:"name"`
	Content string            `json:"content"`
	Links   map[string]string `json:"links"`
	Embeds  map[string]string `json:"embeds"`
}

// BacklinkRef is one page that links to the requested page.
type BacklinkRef struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// NewLinkIndex returns an empty index for the vault cfg locates. It is built by
// Refresh, which the caller runs at startup and again on its refresh tick.
func NewLinkIndex(cfg Config) *LinkIndex {
	return &LinkIndex{cfg: cfg}
}

// Refresh brings the index up to date with the working tree. It walks the vault
// (stat only), re-reads the files whose size or modification time moved, and
// drops the files that vanished. It is the only expensive operation here and it
// runs on the refresh tick, never on the request path.
//
// A walk that fails part-way leaves the previous index serving: a page view over
// a slightly stale index beats a page view that errors because one directory was
// momentarily unreadable.
func (i *LinkIndex) Refresh(ctx context.Context) error {
	i.buildMu.Lock()
	defer i.buildMu.Unlock()
	return i.refreshLocked(ctx)
}

// refreshLocked is one build. The caller holds buildMu, which is what makes
// Ensure's second Built() check authoritative.
func (i *LinkIndex) refreshLocked(ctx context.Context) error {
	previous := i.snapshot()
	files, changed, err := i.refreshFiles(ctx, previous.files)
	if err != nil {
		return err
	}
	if !changed && previous.built {
		// Nothing in the tree moved: the published maps already answer the same
		// link questions, so skip rebuilding them and skip the swap.
		return nil
	}
	names, inbound := linkMaps(files)

	i.mu.Lock()
	i.names = names
	i.files = files
	i.inbound = inbound
	i.built = true
	i.mu.Unlock()
	return nil
}

// refreshFiles returns the next per-file link entries. It uses git's changed
// set over the whole vault when the vault is a git working tree and the full
// walk is not due; otherwise, or when git fails, it walks the whole tree. The
// first build always walks: there is no previous state to update.
func (i *LinkIndex) refreshFiles(
	ctx context.Context,
	previous map[string]fileLinks,
) (map[string]fileLinks, bool, error) {
	if previous == nil || i.head == "" || time.Since(i.lastWalk) >= linkFullWalkInterval {
		return i.fullWalk(ctx, previous)
	}
	head := ResolveHead(i.cfg.VaultPath)
	if head == "" {
		return i.fullWalk(ctx, previous)
	}
	files, changed, err := i.updateChanged(ctx, previous, i.head)
	if err != nil {
		glog.V(2).Infof(
			"link index: changed-set refresh of %q failed, walking: %v",
			i.cfg.VaultName,
			err,
		)
		return i.fullWalk(ctx, previous)
	}
	i.head = head
	return files, changed, nil
}

// fullWalk walks the whole vault and resets the incremental base. The head is
// captured before the walk so a commit landing mid-walk is re-listed by the next
// diff instead of being missed. The seen set is seeded with the working-tree
// changes already present, so a page edited and then reverted or deleted before
// the next refresh is re-checked as a ghost instead of lingering.
func (i *LinkIndex) fullWalk(
	ctx context.Context,
	previous map[string]fileLinks,
) (map[string]fileLinks, bool, error) {
	head := ResolveHead(i.cfg.VaultPath)
	files, changed, err := i.readTree(ctx, previous)
	if err != nil {
		return nil, false, err
	}
	i.head = head
	i.lastWalk = time.Now()
	i.seen = nil
	if head != "" {
		if paths, pathsErr := changedLinkPaths(ctx, i.cfg.VaultPath, head); pathsErr == nil {
			i.seen = linkPathSet(paths)
		}
	}
	return files, changed, nil
}

// updateChanged applies the files git reports changed since base to a copy of
// previous. A path that vanished is dropped, a path whose size and modification
// time still match its previous entry is reused, and anything else is re-read.
// The previous tick's seen set is applied once more as ghosts, so a page edited
// in the working tree and then reverted (or an untracked page deleted before it
// was committed) leaves the index instead of lingering until the next walk.
func (i *LinkIndex) updateChanged(
	ctx context.Context,
	previous map[string]fileLinks,
	base string,
) (map[string]fileLinks, bool, error) {
	changedPaths, err := changedLinkPaths(ctx, i.cfg.VaultPath, base)
	if err != nil {
		return nil, false, err
	}
	current := linkPathSet(changedPaths)
	work := make([]string, 0, len(changedPaths)+len(i.seen))
	work = append(work, changedPaths...)
	for rel := range i.seen {
		if _, ok := current[rel]; ok {
			continue
		}
		work = append(work, rel)
	}
	sort.Strings(work)

	if len(work) == 0 {
		// Nothing moved since the last refresh: keep the previous map as it is
		// instead of copying every entry into an identical one.
		i.seen = nil
		return previous, false, nil
	}

	files := make(map[string]fileLinks, len(previous)+len(work))
	for rel, entry := range previous {
		files[rel] = entry
	}
	root, err := os.OpenRoot(i.cfg.VaultPath)
	if err != nil {
		return nil, false, errors.Wrap(ctx, err, "open vault root for the link index")
	}
	defer func() { _ = root.Close() }()

	failed := make(map[string]struct{})
	changed := false
	for _, rel := range work {
		ok, entryChanged := i.applyChangedLink(root, rel, files, previous)
		if !ok {
			failed[rel] = struct{}{}
		}
		if entryChanged {
			changed = true
		}
	}
	nextSeen := make(map[string]struct{}, len(current)+len(failed))
	for rel := range current {
		nextSeen[rel] = struct{}{}
	}
	for rel := range failed {
		nextSeen[rel] = struct{}{}
	}
	i.seen = nextSeen
	return files, changed, nil
}

// applyChangedLink updates files for one changed or ghost path. It returns
// ok=false when the path could not be applied (a read failure) so the caller
// retries it on the next refresh instead of dropping the page permanently, and
// changed=true when the entry was added, removed or differs from its previous
// value, so the caller knows whether the published maps need rebuilding.
func (i *LinkIndex) applyChangedLink(
	root *os.Root,
	rel string,
	files map[string]fileLinks,
	previous map[string]fileLinks,
) (bool, bool) {
	info, err := root.Lstat(rel)
	if err != nil {
		if stderrors.Is(err, fs.ErrNotExist) {
			_, existed := files[rel]
			delete(files, rel)
			return true, existed
		}
		glog.V(2).Infof("link index: stat page %s: %v", rel, err)
		return false, false
	}
	if info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		_, existed := files[rel]
		delete(files, rel)
		return true, existed
	}
	if known, ok := previous[rel]; ok &&
		known.size == info.Size() && known.modTime == info.ModTime().UnixNano() {
		files[rel] = known
		return true, false
	}
	raw, readErr := root.ReadFile(rel)
	if readErr != nil {
		_, existed := files[rel]
		delete(files, rel)
		if stderrors.Is(readErr, fs.ErrNotExist) {
			return true, existed
		}
		glog.V(2).Infof("link index: skip page %s: %v", rel, readErr)
		return false, existed
	}
	i.recordRead(rel)
	entry := fileLinks{
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
		targets: LinkTargets(string(raw)),
	}
	files[rel] = entry
	prev, existed := previous[rel]
	return true, !existed || !sameFileLinks(prev, entry)
}

// linkPathSet turns a list of vault-relative paths into a set.
func linkPathSet(paths []string) map[string]struct{} {
	set := make(map[string]struct{}, len(paths))
	for _, rel := range paths {
		set[rel] = struct{}{}
	}
	return set
}

// readTree returns one entry per markdown file in the vault, reusing the
// previous entry for every file whose size and modification time are unchanged.
// It reads through an os.Root so a path cannot be redirected outside the vault
// between the walk and the read.
func (i *LinkIndex) readTree(
	ctx context.Context,
	previous map[string]fileLinks,
) (map[string]fileLinks, bool, error) {
	root, err := os.OpenRoot(i.cfg.VaultPath)
	if err != nil {
		return nil, false, errors.Wrap(ctx, err, "open vault root for the link index")
	}
	defer func() { _ = root.Close() }()

	files := make(map[string]fileLinks, len(previous))
	changed, err := i.walkTree(root, files, previous)
	if err != nil {
		return nil, false, errors.Wrap(ctx, err, "walk vault for the link index")
	}
	if !changed && linksChanged(files, previous) {
		changed = true
	}
	return files, changed, nil
}

// walkTree fills files from the vault walk, reusing previous entries for
// unchanged files, and reports whether any read page differs from previous.
func (i *LinkIndex) walkTree(
	root *os.Root,
	files map[string]fileLinks,
	previous map[string]fileLinks,
) (bool, error) {
	changed := false
	err := filepath.WalkDir(i.cfg.VaultPath, func(p string, d fs.DirEntry, walkErr error) error {
		// An unreadable entry is skipped rather than failing the walk: one
		// permission problem must not blank the whole index.
		if walkErr != nil || d == nil {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && p != i.cfg.VaultPath {
				return filepath.SkipDir
			}
			return nil
		}
		rel, ok := pageRelPath(i.cfg.VaultPath, p, d)
		if !ok {
			return nil
		}
		if entry, kept := reuseEntry(rel, d, previous); kept {
			files[rel] = entry
			return nil
		}
		if entry, read := i.readEntry(root, rel, d); read {
			files[rel] = entry
			if prev, existed := previous[rel]; !existed || !sameFileLinks(prev, entry) {
				changed = true
			}
		}
		return nil
	})
	return changed, err
}

// linksChanged reports whether files differs from previous in size or keys,
// catching a deletion the per-entry comparison in walkTree cannot see.
func linksChanged(files, previous map[string]fileLinks) bool {
	if len(files) != len(previous) {
		return true
	}
	for rel := range previous {
		if _, ok := files[rel]; !ok {
			return true
		}
	}
	return false
}

// pageRelPath returns a markdown file's vault-relative slash path. A directory,
// a non-markdown file and a symlinked file are all rejected: the walk must not
// follow a symlink that could point outside the vault.
func pageRelPath(vaultPath, p string, d fs.DirEntry) (string, bool) {
	if !strings.HasSuffix(d.Name(), ".md") || d.Type()&fs.ModeSymlink != 0 {
		return "", false
	}
	rel, err := filepath.Rel(vaultPath, p)
	if err != nil {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// reuseEntry returns the previous entry for a file whose size and modification
// time are unchanged, so an idle tick allocates nothing and reads nothing.
func reuseEntry(rel string, d fs.DirEntry, previous map[string]fileLinks) (fileLinks, bool) {
	known, ok := previous[rel]
	if !ok {
		return fileLinks{}, false
	}
	info, err := d.Info()
	if err != nil {
		return fileLinks{}, false
	}
	if known.size != info.Size() || known.modTime != info.ModTime().UnixNano() {
		return fileLinks{}, false
	}
	return known, true
}

// readEntry reads one page and extracts its link targets. A read that fails is
// skipped rather than failing the walk, for the same reason an unreadable entry
// is.
func (i *LinkIndex) readEntry(root *os.Root, rel string, d fs.DirEntry) (fileLinks, bool) {
	info, err := d.Info()
	if err != nil {
		return fileLinks{}, false
	}
	raw, readErr := root.ReadFile(rel)
	if readErr != nil {
		glog.V(2).Infof("link index: skip page %s: %v", rel, readErr)
		return fileLinks{}, false
	}
	i.recordRead(rel)
	return fileLinks{
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
		targets: LinkTargets(string(raw)),
	}, true
}

// recordRead reports a page read and parse to the test hook, when one is set.
func (i *LinkIndex) recordRead(rel string) {
	if i.readHook != nil {
		i.readHook(rel)
	}
}

// sameFileLinks reports whether two entries carry the same stat and link
// targets, so a refresh that re-read a page whose targets did not move knows
// the published maps do not need rebuilding.
func sameFileLinks(a, b fileLinks) bool {
	if a.size != b.size || a.modTime != b.modTime || len(a.targets) != len(b.targets) {
		return false
	}
	for idx := range a.targets {
		if a.targets[idx] != b.targets[idx] {
			return false
		}
	}
	return true
}

// linkMaps builds the name→relative-path map and the target→inbound-set map
// from the per-file link targets.
//
// The name map prefers the lexically-first relative path for a duplicated
// basename, so the same target always resolves to the same page. The daily notes
// are the only real collision, and a walk-order-dependent answer would differ
// between restarts.
func linkMaps(files map[string]fileLinks) (map[string]string, map[string][]string) {
	names := make(map[string]string, len(files))
	for rel := range files {
		name := strings.TrimSuffix(path.Base(rel), ".md")
		if existing, ok := names[name]; !ok || rel < existing {
			names[name] = rel
		}
	}
	inbound := make(map[string][]string, len(names))
	for rel, entry := range files {
		for _, target := range entry.targets {
			// A root-level page linking to itself is not a backlink: this is
			// vault-markdown's own rule (it compares the page key without its .md
			// suffix to the target), and the rendered page applies a basename
			// filter on top of it.
			if strings.TrimSuffix(rel, ".md") == target {
				continue
			}
			inbound[target] = append(inbound[target], rel)
		}
	}
	for target := range inbound {
		sort.Strings(inbound[target])
	}
	return names, inbound
}

// snapshot returns the current state under the read lock.
func (i *LinkIndex) snapshot() linkSnapshot {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return linkSnapshot{names: i.names, files: i.files, inbound: i.inbound, built: i.built}
}

// VaultName is the vault this index answers for.
func (i *LinkIndex) VaultName() string { return i.cfg.VaultName }

// IsNotFound reports whether err means the page cannot be served: it is absent,
// its path is not a markdown path inside the vault, or it is reached through a
// symlink that leaves the vault. The HTTP layer maps exactly this to a 404.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if stderrors.Is(err, fs.ErrNotExist) {
		return true
	}
	message := err.Error()
	// os.Root refuses an escaping path with its own sentinel rather than
	// fs.ErrNotExist, and the sentinel is not exported, so the message is the
	// only handle. Both spellings are checked: the root's escape refusal, and
	// the one this package used before the read moved onto os.Root.
	return strings.Contains(message, "escapes from parent") ||
		strings.Contains(message, "symlink outside vault")
}

// Built reports whether a build has completed.
func (i *LinkIndex) Built() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.built
}

// Ensure builds the index on first use, so the first page view after a restart
// is correct without the caller having run Refresh first. Concurrent cold
// callers share one build: the second check runs under buildMu, which a
// concurrent build holds.
func (i *LinkIndex) Ensure(ctx context.Context) error {
	if i.Built() {
		return nil
	}
	i.buildMu.Lock()
	defer i.buildMu.Unlock()
	if i.Built() {
		return nil
	}
	return i.refreshLocked(ctx)
}

// Page returns one page's body plus the links and embeds a renderer needs. The
// body is read from disk so a just-edited page renders fresh; the resolution of
// its targets comes from the index.
func (i *LinkIndex) Page(ctx context.Context, pagePath string) (*PageContent, error) {
	if err := i.Ensure(ctx); err != nil {
		return nil, err
	}
	rel, err := i.pageRelPath(pagePath)
	if err != nil {
		return nil, err
	}
	root, err := i.openRoot(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	raw, err := readPageFile(ctx, root, rel)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSuffix(path.Base(pagePath), ".md")
	embeds := i.expandEmbeds(ctx, root, raw)
	links := i.resolveLinks(raw, embeds, name, pagePath)
	return &PageContent{
		Vault:   i.cfg.VaultName,
		Path:    pagePath,
		Name:    name,
		Content: raw,
		Links:   links,
		Embeds:  embeds,
	}, nil
}

// Backlinks returns every page whose body links to the page at pagePath, sorted
// by relative path. The set matches github.com/bborbe/vault-markdown's
// Backlinks exactly, including the case where a root-level page links to itself;
// the caller applies its own self filter.
func (i *LinkIndex) Backlinks(ctx context.Context, pagePath string) ([]BacklinkRef, error) {
	if err := i.Ensure(ctx); err != nil {
		return nil, err
	}
	rel, err := i.pageRelPath(pagePath)
	if err != nil {
		return nil, err
	}
	root, err := i.openRoot(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	// The page must exist for its backlinks to be a meaningful answer: a typo in
	// the path would otherwise read as "nobody links to this", which is a wrong
	// answer where a 404 is the right one.
	if err := statPage(ctx, root, rel); err != nil {
		return nil, err
	}
	name := strings.TrimSuffix(path.Base(pagePath), ".md")
	i.mu.RLock()
	rels := i.inbound[name]
	i.mu.RUnlock()
	refs := make([]BacklinkRef, 0, len(rels))
	for _, rel := range rels {
		refs = append(refs, BacklinkRef{
			Path: rel,
			Name: strings.TrimSuffix(path.Base(rel), ".md"),
		})
	}
	return refs, nil
}

// pageRelPath validates a vault-relative page path and returns it in the slash
// form os.Root takes. A path that is empty, absolute, escapes the vault, or does
// not end in .md is rejected, which is the same guard the HTTP route needs.
//
// Validation is not the security boundary on its own: the read goes through
// os.Root, which refuses to follow any symlink that leaves the vault — including
// one on an intermediate directory, which a path check cannot see.
func (i *LinkIndex) pageRelPath(pagePath string) (string, error) {
	if pagePath == "" || strings.HasPrefix(pagePath, "/") || !strings.HasSuffix(pagePath, ".md") {
		return "", os.ErrNotExist
	}
	for _, segment := range strings.Split(pagePath, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", os.ErrNotExist
		}
	}
	return pagePath, nil
}

// openRoot opens the vault as an os.Root, so every read below is confined to it.
func (i *LinkIndex) openRoot(ctx context.Context) (*os.Root, error) {
	root, err := os.OpenRoot(i.cfg.VaultPath)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "open vault root")
	}
	return root, nil
}

// resolveLinks returns the target→relative-path map for every wikilink target
// the page carries after embed expansion — the body's targets plus the ones its
// frontmatter holds, because the renderer emits a frontmatter wikilink value as
// an anchor too. A target that resolves to the requested page itself maps to
// pagePath, so a self-link stays on the page the caller asked for rather than
// jumping to the index's copy of the same name.
func (i *LinkIndex) resolveLinks(
	body string,
	embeds map[string]string,
	pageName string,
	pagePath string,
) map[string]string {
	expanded := expandEmbedBodies(body, embeds)
	i.mu.RLock()
	defer i.mu.RUnlock()
	links := map[string]string{}
	for _, target := range PageLinkTargets(expanded) {
		if target == pageName {
			links[target] = pagePath
			continue
		}
		if rel, ok := i.names[target]; ok {
			links[target] = rel
		}
	}
	return links
}

// expandEmbeds returns the body of every page the body embeds on a line of its
// own. Only the top level expands, mirroring the renderer: an embed inside an
// inlined body is dropped there, so its body is not needed here.
func (i *LinkIndex) expandEmbeds(
	ctx context.Context,
	root *os.Root,
	body string,
) map[string]string {
	embeds := map[string]string{}
	i.mu.RLock()
	names := i.names
	i.mu.RUnlock()
	for _, line := range strings.Split(normalizeNewlines(body), "\n") {
		target, ok := loneEmbedTarget(line)
		if !ok {
			continue
		}
		rel, known := names[target]
		if !known {
			continue
		}
		raw, err := readPageFile(ctx, root, rel)
		if err != nil {
			continue
		}
		inner := bodyWithoutFrontmatter(normalizeNewlines(raw))
		embeds[target] = inner
	}
	return embeds
}

// expandEmbedBodies replaces each lone-embed line with the embedded body, which
// is what the renderer does before it parses links. Links inside an embedded
// body therefore resolve too, and a link set built from the raw body alone would
// leave them unresolved.
func expandEmbedBodies(body string, embeds map[string]string) string {
	if len(embeds) == 0 {
		return body
	}
	lines := strings.Split(normalizeNewlines(body), "\n")
	for idx, line := range lines {
		target, ok := loneEmbedTarget(line)
		if !ok {
			continue
		}
		if content, found := embeds[target]; found {
			lines[idx] = content
		}
	}
	return strings.Join(lines, "\n")
}

// loneEmbedTarget reports whether a line is nothing but an ![[target]] embed,
// matching the renderer's own test.
func loneEmbedTarget(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "![[") || !strings.HasSuffix(trimmed, "]]") {
		return "", false
	}
	target := strings.TrimSpace(trimmed[3 : len(trimmed)-2])
	if target == "" || strings.ContainsAny(target, "[]") {
		return "", false
	}
	return target, true
}

// statPage reports whether a page exists and may be served. The stat goes
// through os.Root, so a page reached through a symlink that leaves the vault —
// on the file itself or on any directory above it — is refused here.
func statPage(ctx context.Context, root *os.Root, rel string) error {
	if _, err := root.Stat(rel); err != nil {
		return errors.Wrap(ctx, err, "stat page")
	}
	return nil
}

// readPageFile reads one page file through os.Root, which refuses any symlink
// that leaves the vault. The bytes are returned as they are: a page without
// frontmatter is a page, not an error.
func readPageFile(ctx context.Context, root *os.Root, rel string) (string, error) {
	raw, err := root.ReadFile(rel)
	if err != nil {
		return "", errors.Wrap(ctx, err, "read page")
	}
	return string(raw), nil
}

var (
	linkPattern       = regexp.MustCompile(`\[\[([^\]]*)\]\]`)
	fencedBlock       = regexp.MustCompile("(?s)```.*?```")
	tildeBlock        = regexp.MustCompile("(?s)~~~.*?~~~")
	inlineCode        = regexp.MustCompile("`[^`\n]*`")
	frontmatterMarker = "---"
)

// LinkTargets returns the page names a body links to, with the same rules
// github.com/bborbe/vault-markdown's Backlinks applies: a link inside the
// frontmatter, a fenced block or an inline code span does not count, and the
// target is the text before the first `|` or `#` with no trimming — so
// `[[Foo #anchor]]` is not a link to Foo, exactly as Backlinks decides it.
func LinkTargets(content string) []string {
	return linkTargetsIn(linkableText(content))
}

// PageLinkTargets returns every wikilink target a page renderer must resolve:
// the body's targets, plus the ones the frontmatter carries. The body set is
// exactly LinkTargets — the set the index and Backlinks use — and the
// frontmatter set is added here because the renderer emits a frontmatter
// wikilink value as an anchor too, and the resolver it is handed can only
// answer for a target this map carries. The two stay separate on purpose: a
// page that links to another only from its frontmatter is not that page's
// backlink.
func PageLinkTargets(content string) []string {
	body := LinkTargets(content)
	front := linkTargetsIn(frontmatterBlock(normalizeNewlines(content)))
	if len(front) == 0 {
		return body
	}
	seen := make(map[string]struct{}, len(body)+len(front))
	targets := make([]string, 0, len(body)+len(front))
	for _, target := range append(body, front...) {
		if _, ok := seen[target]; ok {
			continue
		}
		seen[target] = struct{}{}
		targets = append(targets, target)
	}
	return targets
}

// linkTargetsIn returns the wikilink targets of an already-filtered text,
// split at the first `|` or `#` with no trimming and deduplicated in order.
func linkTargetsIn(text string) []string {
	seen := map[string]struct{}{}
	targets := make([]string, 0, 8)
	for _, match := range linkPattern.FindAllStringSubmatch(text, -1) {
		// Clone the target: a substring of the page body keeps the whole body
		// alive, and the index holds one of these per link for the life of the
		// process — measured at ~490 MB of retained bodies across the local
		// vault set before the clone.
		target := strings.Clone(match[1])
		if idx := strings.IndexAny(target, "|#"); idx >= 0 {
			target = target[:idx]
		}
		if target == "" {
			continue
		}
		if _, ok := seen[target]; ok {
			continue
		}
		seen[target] = struct{}{}
		targets = append(targets, target)
	}
	return targets
}

// linkableText drops the frontmatter, fenced blocks and inline code, so a link
// shown as code is not counted.
func linkableText(content string) string {
	body := bodyWithoutFrontmatter(normalizeNewlines(content))
	body = fencedBlock.ReplaceAllString(body, "")
	body = tildeBlock.ReplaceAllString(body, "")
	return inlineCode.ReplaceAllString(body, "")
}

// frontmatterBlock returns the YAML text of a leading frontmatter block, or the
// empty string when the source carries none. It is the mirror of
// bodyWithoutFrontmatter, which returns the other half.
func frontmatterBlock(source string) string {
	if !strings.HasPrefix(source, frontmatterMarker+"\n") {
		return ""
	}
	rest := source[len(frontmatterMarker)+1:]
	if strings.HasPrefix(rest, frontmatterMarker) {
		return ""
	}
	end := strings.Index(rest, "\n"+frontmatterMarker)
	if end < 0 {
		return ""
	}
	return rest[:end]
}

// normalizeNewlines makes CRLF and LF sources compare equal.
func normalizeNewlines(source string) string {
	return strings.ReplaceAll(source, "\r\n", "\n")
}

// bodyWithoutFrontmatter drops a leading YAML frontmatter block. A source
// without frontmatter is returned unchanged.
func bodyWithoutFrontmatter(source string) string {
	if !strings.HasPrefix(source, frontmatterMarker+"\n") {
		return source
	}
	rest := source[len(frontmatterMarker)+1:]
	if strings.HasPrefix(rest, frontmatterMarker) {
		return strings.TrimPrefix(rest[len(frontmatterMarker):], "\n")
	}
	end := strings.Index(rest, "\n"+frontmatterMarker)
	if end < 0 {
		return source
	}
	return strings.TrimPrefix(rest[end+len(frontmatterMarker)+1:], "\n")
}

// LinkRegistry maps a vault name to its link index, so one multi-vault instance
// can answer a page read for any vault it serves.
type LinkRegistry struct {
	mu      sync.RWMutex
	byVault map[string]*LinkIndex
	primary string
}

// NewLinkRegistry returns a registry with the primary vault registered. A caller
// attaches the other vaults it serves with Attach.
func NewLinkRegistry(primary *LinkIndex) *LinkRegistry {
	registry := &LinkRegistry{byVault: map[string]*LinkIndex{}}
	if primary != nil {
		registry.primary = strings.ToLower(primary.cfg.VaultName)
	}
	registry.Attach(primary)
	return registry
}

// Attach registers another vault's index. A nil index, or one whose vault has no
// name, is ignored, so a caller that could not build one does not have to
// branch.
func (r *LinkRegistry) Attach(index *LinkIndex) {
	if index == nil || index.cfg.VaultName == "" {
		return
	}
	r.mu.Lock()
	r.byVault[strings.ToLower(index.cfg.VaultName)] = index
	r.mu.Unlock()
}

// For returns the index for a vault name, case-insensitively. An empty name
// selects the primary vault, which is what a single-vault deployment expects.
func (r *LinkRegistry) For(vaultName string) (*LinkIndex, bool) {
	key := strings.ToLower(strings.TrimSpace(vaultName))
	if key == "" {
		key = r.primary
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	index, ok := r.byVault[key]
	return index, ok
}

// Indexes returns every registered index, so a caller can refresh them all.
func (r *LinkRegistry) Indexes() []*LinkIndex {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*LinkIndex, 0, len(r.byVault))
	for _, index := range r.byVault {
		out = append(out, index)
	}
	return out
}
