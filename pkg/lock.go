// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"strings"
	"time"

	"github.com/bborbe/vault-cli/pkg/domain"
)

// LockSkewMargin is the constant skew margin S that absorbs clock skew between
// clusters: a lock is live while lock_valid_until + LockSkewMargin >= now.
// It matches git-rest's own 2-minute margin.
const LockSkewMargin = 2 * time.Minute

// LockLive reports whether a lock with the given lock_id and lock_valid_until is
// live at now on vault-api's clock. A lock with an empty lock_id is not live. A
// lock_valid_until that is empty or unparseable counts as live (fail closed).
// Otherwise the lock is live while lock_valid_until + LockSkewMargin >= now.
func LockLive(lockID string, lockValidUntil string, now time.Time) bool {
	if lockID == "" {
		return false
	}
	if lockValidUntil == "" {
		return true
	}
	until, err := time.Parse(time.RFC3339, lockValidUntil)
	if err != nil {
		return true
	}
	return !until.Add(LockSkewMargin).Before(now)
}

// scanFrontmatterList returns the entries of a top-level YAML list field (the
// indented `- value` lines following `key:` inside the frontmatter block) for
// pages the YAML parser rejected. Values keep their scalar form with surrounding
// quotes trimmed. Returns an empty non-nil slice when the key is absent.
func scanFrontmatterList(content string, key string) []string {
	result := []string{}
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return result
	}
	inList := false
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" {
			break
		}
		if inList {
			if strings.HasPrefix(trimmed, "-") {
				value := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
				result = append(result, strings.Trim(value, `"'`))
				continue
			}
			if line == trimmed && trimmed != "" {
				break
			}
			continue
		}
		if line != trimmed || strings.HasPrefix(trimmed, "#") {
			continue
		}
		name, _, found := strings.Cut(trimmed, ":")
		if found && strings.TrimSpace(name) == key {
			inList = true
		}
	}
	return result
}

// lockFieldString reads one lock scalar from the parsed frontmatter. The YAML
// parser turns an unquoted RFC3339 timestamp into a time.Time, so a timestamp is
// rendered back as RFC3339 rather than Go's default time format, which would not
// parse as the lock expiry and would read as fail-closed live forever.
func lockFieldString(task *domain.Task, key string) string {
	switch v := task.Get(key).(type) {
	case string:
		return v
	case time.Time:
		return v.Format(time.RFC3339Nano)
	default:
		return task.GetString(key)
	}
}

// applyLockFields projects the five lock fields onto item from the parsed task
// frontmatter, but only while the lock feature is enabled. When disabled the
// fields stay at their zero values, so task rows are identical to before.
func (i *Index) applyLockFields(item *TaskItem, task *domain.Task) {
	if !i.cfg.LockEnabled {
		return
	}
	item.LockCluster = lockFieldString(task, "lock_cluster")
	item.LockJob = lockFieldString(task, "lock_job")
	item.LockID = lockFieldString(task, "lock_id")
	item.LockValidUntil = lockFieldString(task, "lock_valid_until")
	item.LockKeys = nonNilStrings(task.GetStringSlice("lock_keys"))
}

// applyDegradedLockFields projects the five lock fields onto a degraded row from
// the line-scanned frontmatter, so a page whose YAML failed to parse but still
// carries lock fields appears in the live-lock list instead of vanishing.
func (i *Index) applyDegradedLockFields(
	item *TaskItem,
	fields map[string]string,
	content string,
) {
	if !i.cfg.LockEnabled {
		return
	}
	item.LockCluster = fields["lock_cluster"]
	item.LockJob = fields["lock_job"]
	item.LockID = fields["lock_id"]
	item.LockValidUntil = fields["lock_valid_until"]
	item.LockKeys = scanFrontmatterList(content, "lock_keys")
}
