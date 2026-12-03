// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"
)

// pageStamp is what a stat-diff poll compares per file. Size and modification
// time together catch a write that keeps the same length, which a size-only diff
// would miss.
type pageStamp struct {
	ModTime time.Time
	Size    int64
}

// ScanPageStamps lists every page file in the three domain directories and
// returns its path and stamp. It stats but never reads, so a tick over a vault
// with tens of thousands of pages costs a directory walk rather than an index
// build. A directory that cannot be read contributes nothing: Build reports that
// failure itself.
func ScanPageStamps(ctx context.Context, cfg Config) map[string]pageStamp {
	stamps := make(map[string]pageStamp)
	for _, dir := range []string{cfg.TasksDir, cfg.GoalsDir, cfg.TopicsDir} {
		scanPageDir(ctx, cfg.VaultPath, dir, stamps)
	}
	return stamps
}

// scanPageDir records one directory's page stamps. A full-vault walk can take
// seconds, so the context is checked periodically rather than once per file.
func scanPageDir(ctx context.Context, vaultPath, dir string, stamps map[string]pageStamp) {
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(filepath.Join(vaultPath, dir))
	if err != nil {
		return
	}
	for n, entry := range entries {
		if n%1024 == 0 {
			select {
			case <-ctx.Done():
				return
			default:
			}
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		stamps[filepath.Join(dir, entry.Name())] = pageStamp{
			ModTime: info.ModTime(),
			Size:    info.Size(),
		}
	}
}

// DiffPageStamps returns the paths created or changed between old and next, and
// the paths removed. The order is unspecified.
func DiffPageStamps(old, next map[string]pageStamp) (changed, removed []string) {
	for path, stamp := range next {
		prev, present := old[path]
		if !present || !prev.ModTime.Equal(stamp.ModTime) || prev.Size != stamp.Size {
			changed = append(changed, path)
		}
	}
	for path := range old {
		if _, present := next[path]; !present {
			removed = append(removed, path)
		}
	}
	return changed, removed
}

// ApplyPageStamps applies a stat-diff to the index: each changed page is read and
// upserted, each removed page is dropped. It is the polling counterpart of the
// filesystem watch for an attached vault whose page count makes a per-file watch
// too expensive — the local watch holds one descriptor per watched file, so a
// 31k-page vault cannot use it.
// It returns the paths whose read failed. The caller must keep their previous
// stamp so the next tick retries them; advancing the stamp past a failed read
// would drop that page until the next full rebuild.
func ApplyPageStamps(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	cfg Config,
	changed, removed []string,
) (failed []string) {
	for _, path := range changed {
		dir := filepath.Dir(path)
		name := strings.TrimSuffix(filepath.Base(path), ".md")
		page, err := store.ReadPage(ctx, cfg.VaultPath, dir, name)
		if err != nil {
			glog.Warningf("attached watch: reading %q failed: %v", path, err)
			failed = append(failed, path)
			continue
		}
		switch dir {
		case cfg.TasksDir:
			index.UpsertTask(ctx, page)
		case cfg.GoalsDir:
			index.UpsertGoal(ctx, page)
		case cfg.TopicsDir:
			index.UpsertTopic(ctx, page)
		}
	}
	for _, path := range removed {
		switch {
		case hasDirPrefix(path, cfg.TasksDir):
			index.RemoveTask(path)
		case hasDirPrefix(path, cfg.GoalsDir):
			index.RemoveGoal(path)
		case hasDirPrefix(path, cfg.TopicsDir):
			index.RemoveTopic(path)
		}
	}
	return failed
}

// hasDirPrefix reports whether path sits directly in dir. It compares the whole
// leading segment, so a tasks directory named "Tasks" does not match "Tasks-old".
func hasDirPrefix(path, dir string) bool {
	return dir != "" && strings.HasPrefix(path, dir+string(os.PathSeparator))
}
