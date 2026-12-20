// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"fmt"
	"regexp"
	"sort"
)

// frontmatterWikilinkRe matches one wikilink target inside a rendered
// frontmatter value. The target stops at the first `|` or `#`, so
// `[[Foo|alias]]` and `[[Foo#anchor]]` both name Foo.
var frontmatterWikilinkRe = regexp.MustCompile(`\[\[([^\[\]|#]+)(?:[#|][^\]]*)?\]\]`)

// frontmatterWikilinkTargets returns every `[[target]]` name the frontmatter
// values carry, deduplicated in key order. A caller that treats any frontmatter
// wikilink as a link — the regression sweep's repair-target resolver is one —
// reads them from the page document rather than rendering the untyped
// frontmatter map itself.
func frontmatterWikilinkTargets(frontmatter map[string]any) []string {
	out := []string{}
	seen := map[string]struct{}{}
	keys := make([]string, 0, len(frontmatter))
	for key := range frontmatter {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := fmt.Sprint(frontmatter[key])
		for _, match := range frontmatterWikilinkRe.FindAllStringSubmatch(value, -1) {
			target := match[1]
			if _, ok := seen[target]; ok {
				continue
			}
			seen[target] = struct{}{}
			out = append(out, target)
		}
	}
	return out
}
