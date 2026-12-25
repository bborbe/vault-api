// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bborbe/vault-cli/pkg/storage"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// buildPeakBaselineBytes is the peak live heap (heap/objects) sampled during a
// full Build on the generated fixture at origin/master 1234b3c, before the
// peak-memory change (median of three runs: 111.7, 97.4, 109.9 MiB). SC1
// requires the rebuild peak to be at most 60% of it.
const buildPeakBaselineBytes uint64 = 115186736

// peakHeapSampler samples the live heap objects every millisecond until stopped
// and reports the maximum observed.
type peakHeapSampler struct {
	done chan struct{}
	peak atomic.Uint64
}

func startPeakHeapSampler() *peakHeapSampler {
	s := &peakHeapSampler{done: make(chan struct{})}
	go func() {
		samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-ticker.C:
				metrics.Read(samples)
				v := samples[0].Value.Uint64()
				for {
					old := s.peak.Load()
					if v <= old || s.peak.CompareAndSwap(old, v) {
						break
					}
				}
			}
		}
	}()
	return s
}

func (s *peakHeapSampler) stop() uint64 {
	close(s.done)
	return s.peak.Load()
}

// readHeapObjects returns the current live heap objects in bytes.
func readHeapObjects() uint64 {
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(samples)
	return samples[0].Value.Uint64()
}

// gitCommitFixture makes vaultPath a git repository and commits its contents.
func gitCommitFixture(t *testing.T, vaultPath string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"commit", "-q", "-m", "fixture"},
	} {
		cmd := exec.Command("git", append([]string{"-C", vaultPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, string(out))
		}
	}
}

// writePeakFixture writes a generated vault of 2,000 task pages of ~15 KB each
// (the real vault's average task page size) and commits it, so the build takes
// the production export path.
func writePeakFixture(t *testing.T, vaultPath string) {
	t.Helper()
	const fixturePages = 2000
	tasksDir := filepath.Join(vaultPath, "25 Tasks")
	goalsDir := filepath.Join(vaultPath, "24 Goals")
	if err := os.MkdirAll(tasksDir, 0o700); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	if err := os.MkdirAll(goalsDir, 0o700); err != nil {
		t.Fatalf("mkdir goals: %v", err)
	}
	body := strings.Repeat("lorem ipsum dolor sit amet ", 600)
	for n := 0; n < fixturePages; n++ {
		content := fmt.Sprintf(
			"---\nstatus: in_progress\nphase: execution\nassignee: bborbe\n"+
				"task_identifier: 00000000-0000-0000-0000-%012d\n"+
				"goals:\n    - '[[Some Goal]]'\n---\n\n%s\n%d\n",
			n,
			body,
			n,
		)
		name := filepath.Join(tasksDir, fmt.Sprintf("Task-%05d.md", n))
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	gitCommitFixture(t, vaultPath)
}

// TestBuildPeakAllocation measures the peak live heap during a full index
// rebuild on the generated fixture. Run with:
//
//	go test ./pkg -run TestBuildPeakAllocation -count=1 -v
func TestBuildPeakAllocation(t *testing.T) {
	const fixturePages = 2000
	vaultPath, err := os.MkdirTemp("", "vault-api-peak")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(vaultPath) }()
	writePeakFixture(t, vaultPath)

	storageConfig := storage.DefaultConfig()
	storageConfig.TasksDir = "25 Tasks"
	storageConfig.GoalsDir = "24 Goals"
	store := storage.NewPageStorage(storageConfig)
	metrics := &testMetrics{reads: map[string]int64{}}
	index := vaultapi.NewIndex(vaultapi.Config{
		VaultPath: vaultPath,
		VaultName: "test",
		TasksDir:  "25 Tasks",
		GoalsDir:  "24 Goals",
	}, metrics)

	ctx := context.Background()
	// Warm the live index so the measured build is a rebuild beside it, the
	// production shape (old index + replacement until the swap).
	if err := index.Build(ctx, store); err != nil {
		t.Fatalf("warm build: %v", err)
	}
	runtime.GC()
	liveBefore := readHeapObjects()
	t.Logf(
		"live index heap before rebuild: %d bytes (%.1f MiB)",
		liveBefore,
		float64(liveBefore)/(1024*1024),
	)
	sampler := startPeakHeapSampler()
	buildErr := index.Build(ctx, store)
	peak := sampler.stop()
	if buildErr != nil {
		t.Fatalf("measured build: %v", buildErr)
	}
	items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
	if len(items) != fixturePages {
		t.Fatalf("indexed %d tasks, want %d", len(items), fixturePages)
	}
	t.Logf("build peak live heap: %d bytes (%.1f MiB)", peak, float64(peak)/(1024*1024))
	bar := buildPeakBaselineBytes * 60 / 100
	if peak > bar {
		t.Fatalf(
			"build peak %d bytes exceeds 60%% of baseline %d bytes (bar %d)",
			peak,
			buildPeakBaselineBytes,
			bar,
		)
	}
}
