// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bborbe/vault-cli/pkg/storage"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// lockMemoryPages is the fixture size of the lock memory measurement.
const lockMemoryPages = 40000

// lockMemoryRetainedBarBytes is the retained heap delta per task row the five
// projected lock fields may cost.
const lockMemoryRetainedBarBytes = 150

// writeLockMemoryFixture writes a generated vault of 40,000 compact task pages,
// each carrying the five lock fields, and commits it so the build takes the
// production export path.
func writeLockMemoryFixture(t *testing.T, vaultPath string) {
	t.Helper()
	tasksDir := filepath.Join(vaultPath, "25 Tasks")
	goalsDir := filepath.Join(vaultPath, "24 Goals")
	if err := os.MkdirAll(tasksDir, 0o700); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	if err := os.MkdirAll(goalsDir, 0o700); err != nil {
		t.Fatalf("mkdir goals: %v", err)
	}
	for n := 0; n < lockMemoryPages; n++ {
		content := fmt.Sprintf(
			"---\nstatus: in_progress\nphase: execution\n"+
				"task_identifier: 00000000-0000-0000-0000-%012d\n"+
				"lock_cluster: nuke\nlock_job: j1\nlock_id: id%06d\n"+
				"lock_valid_until: 2026-12-23T23:59:59Z\n"+
				"lock_keys:\n    - task/x\n---\n\nbody %d\n",
			n,
			n,
			n,
		)
		name := filepath.Join(tasksDir, fmt.Sprintf("Task-%05d.md", n))
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	gitCommitFixture(t, vaultPath)
}

// lockMemoryIndex builds an index over vaultPath with the given lock setting
// using a fresh page storage.
func lockMemoryIndex(t *testing.T, vaultPath string, lockEnabled bool) *vaultapi.Index {
	t.Helper()
	storageConfig := storage.DefaultConfig()
	storageConfig.TasksDir = "25 Tasks"
	storageConfig.GoalsDir = "24 Goals"
	store := storage.NewPageStorage(storageConfig)
	index := vaultapi.NewIndex(vaultapi.Config{
		VaultPath:   vaultPath,
		VaultName:   "test",
		TasksDir:    "25 Tasks",
		GoalsDir:    "24 Goals",
		LockEnabled: lockEnabled,
	}, &testMetrics{reads: map[string]int64{}})
	if err := index.Build(context.Background(), store); err != nil {
		t.Fatalf("build (lock=%v): %v", lockEnabled, err)
	}
	return index
}

// peakForLockSetting measures the peak live heap during one full Build on a
// fresh index with the given lock setting.
func peakForLockSetting(t *testing.T, vaultPath string, lockEnabled bool) uint64 {
	t.Helper()
	storageConfig := storage.DefaultConfig()
	storageConfig.TasksDir = "25 Tasks"
	storageConfig.GoalsDir = "24 Goals"
	store := storage.NewPageStorage(storageConfig)
	index := vaultapi.NewIndex(vaultapi.Config{
		VaultPath:   vaultPath,
		VaultName:   "test",
		TasksDir:    "25 Tasks",
		GoalsDir:    "24 Goals",
		LockEnabled: lockEnabled,
	}, &testMetrics{reads: map[string]int64{}})
	runtime.GC()
	sampler := startPeakHeapSampler()
	buildErr := index.Build(context.Background(), store)
	peak := sampler.stop()
	if buildErr != nil {
		t.Fatalf("measured build (lock=%v): %v", lockEnabled, buildErr)
	}
	items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
	if len(items) != lockMemoryPages {
		t.Fatalf("indexed %d tasks, want %d", len(items), lockMemoryPages)
	}
	runtime.KeepAlive(index)
	return peak
}

// retainedForLockSetting measures the live heap retained by one built index
// after a full GC.
func retainedForLockSetting(t *testing.T, vaultPath string, lockEnabled bool) uint64 {
	t.Helper()
	index := lockMemoryIndex(t, vaultPath, lockEnabled)
	runtime.GC()
	runtime.GC()
	retained := readHeapObjects()
	runtime.KeepAlive(index)
	return retained
}

// TestLockMemory measures the 40,000-task rebuild peak and retained heap with
// the lock feature off and on. It is opt-in so the ordinary test suite stays
// fast:
//
//	LOCK_MEMORY_MEASURE=1 go test ./pkg -run TestLockMemory -count=1 -timeout 30m -v
func TestLockMemory(t *testing.T) {
	if os.Getenv("LOCK_MEMORY_MEASURE") != "1" {
		t.Skip("set LOCK_MEMORY_MEASURE=1 to run the 40,000-task lock memory measurement")
	}
	vaultPath, err := os.MkdirTemp("", "vault-api-lock-memory")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(vaultPath) }()
	writeLockMemoryFixture(t, vaultPath)

	peakOff := peakForLockSetting(t, vaultPath, false)
	peakOn := peakForLockSetting(t, vaultPath, true)
	t.Logf(
		"lock memory peak: flag-off=%d bytes (%.1f MiB), flag-on=%d bytes (%.1f MiB), ratio=%.3f",
		peakOff,
		float64(peakOff)/(1024*1024),
		peakOn,
		float64(peakOn)/(1024*1024),
		float64(peakOn)/float64(peakOff),
	)
	if peakOn > peakOff*110/100 {
		t.Fatalf(
			"flag-on build peak %d bytes exceeds 110%% of flag-off peak %d bytes",
			peakOn,
			peakOff,
		)
	}

	runtime.GC()
	retainedOff := retainedForLockSetting(t, vaultPath, false)
	runtime.GC()
	retainedOn := retainedForLockSetting(t, vaultPath, true)
	delta := int64(retainedOn) - int64(retainedOff)
	perRow := float64(delta) / float64(lockMemoryPages)
	t.Logf(
		"lock memory retained: flag-off=%d bytes, flag-on=%d bytes, delta=%d bytes, per-row=%.2f bytes",
		retainedOff,
		retainedOn,
		delta,
		perRow,
	)
	if perRow > lockMemoryRetainedBarBytes {
		t.Fatalf(
			"retained lock delta %.2f bytes/row exceeds %d",
			perRow,
			lockMemoryRetainedBarBytes,
		)
	}
}
