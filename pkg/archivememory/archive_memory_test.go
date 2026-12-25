// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package archivememory_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

const (
	archiveMemoryLivePages   = 2000
	archiveMemoryPages       = 40000
	archiveMemoryMaxRetained = 32 * 1024 * 1024
	archiveMemoryTitlePrefix = "Archived-"
)

// writeArchiveMemoryFixture writes the shared live fixture — 2,000 task pages of
// ~15 KB each — and, when withArchive is true, 40,000 small finished archived
// pages under 25 Tasks/archive/2026/12/01/. It commits the tree once so the
// build takes the production export path.
func writeArchiveMemoryFixture(t *testing.T, vaultPath string, withArchive bool) {
	t.Helper()
	tasksDir := filepath.Join(vaultPath, "25 Tasks")
	goalsDir := filepath.Join(vaultPath, "24 Goals")
	for _, dir := range []string{tasksDir, goalsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	writeArchiveMemoryLivePages(t, tasksDir)
	if withArchive {
		writeArchiveMemoryArchivedPages(t, tasksDir)
	}
	gitCommitFixture(t, vaultPath)
}

// writeArchiveMemoryLivePages writes the 2,000 live pages of the fixture.
func writeArchiveMemoryLivePages(t *testing.T, tasksDir string) {
	t.Helper()
	body := strings.Repeat("lorem ipsum dolor sit amet ", 600)
	for n := 0; n < archiveMemoryLivePages; n++ {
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
}

// writeArchiveMemoryArchivedPages writes the 40,000 small archived pages of the
// fixture directly, without a per-file git commit.
func writeArchiveMemoryArchivedPages(t *testing.T, tasksDir string) {
	t.Helper()
	dir := filepath.Join(tasksDir, "archive", "2026", "12", "01")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	for n := 0; n < archiveMemoryPages; n++ {
		content := fmt.Sprintf(
			"---\nstatus: completed\ntask_identifier: 11111111-0000-0000-0000-%012d\n---\n",
			n,
		)
		name := filepath.Join(dir, fmt.Sprintf("%s%05d.md", archiveMemoryTitlePrefix, n))
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// newArchiveMemoryIndex builds and returns an index over vaultPath.
func newArchiveMemoryIndex(t *testing.T, vaultPath string) *vaultapi.Index {
	t.Helper()
	store := archiveMemoryStore()
	index := vaultapi.NewIndex(vaultapi.Config{
		VaultPath: vaultPath,
		VaultName: "test",
		TasksDir:  "25 Tasks",
		GoalsDir:  "24 Goals",
	}, vaultapi.NewNoopMetrics())
	if err := index.Build(context.Background(), store); err != nil {
		t.Fatalf("build index for %s: %v", vaultPath, err)
	}
	return index
}

func archiveMemoryStore() storage.PageStorage {
	storageConfig := storage.DefaultConfig()
	storageConfig.TasksDir = "25 Tasks"
	storageConfig.GoalsDir = "24 Goals"
	return storage.NewPageStorage(storageConfig)
}

// measureRetainedIndexHeap builds an index over vaultPath, collects garbage and
// returns the live heap objects in bytes while the index is still reachable,
// then drops the index and collects again so the caller's next measurement does
// not include it.
func measureRetainedIndexHeap(t *testing.T, vaultPath string) uint64 {
	t.Helper()
	var heap uint64
	func() {
		index := newArchiveMemoryIndex(t, vaultPath)
		runtime.GC()
		heap = readHeapObjects()
		runtime.KeepAlive(index)
	}()
	runtime.GC()
	return heap
}

// serveTaskList drives the real router list path and returns the response body.
func serveTaskList(t *testing.T, vaultPath string, index *vaultapi.Index) []byte {
	t.Helper()
	clock := libtime.NewCurrentDateTime()
	clock.SetNow(libtime.NewDateTime(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	router := handler.NewHandler(
		context.Background(),
		index,
		archiveMemoryStore(),
		"",
		vaultPath,
		"25 Tasks",
		"test",
		nil,
		clock,
		nil,
		nil,
		nil,
	)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/tasks", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tasks: status %d: %s", recorder.Code, recorder.Body.String())
	}
	return recorder.Body.Bytes()
}

// normalizedArchiveMemoryListBody decodes a list body and drops the wall-clock
// readings that differ between two builds of the same fixture: index_age_seconds,
// and each row's updated_at, which the export path stamps with its extraction
// time (time.Now). Every other byte must match.
func normalizedArchiveMemoryListBody(t *testing.T, body []byte) string {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode list body: %v", err)
	}
	delete(decoded, "index_age_seconds")
	if items, ok := decoded["items"].([]any); ok {
		for _, raw := range items {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if _, present := item["updated_at"]; present {
				item["updated_at"] = "normalized"
			}
		}
	}
	normalized, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("marshal normalized list body: %v", err)
	}
	return string(normalized)
}

// TestArchiveIndexMemory pins the archive table's retained memory, the build
// peak and the list behaviour on a vault with 40,000 archived pages. Run with:
//
//	go test ./pkg/archivememory -run TestArchiveIndexMemory -count=1 -v
func TestArchiveIndexMemory(t *testing.T) {
	vaultWithout, vaultWith := archiveMemoryFixtures(t)
	baselineHeap := measureRetainedIndexHeap(t, vaultWithout)

	sampler := startPeakHeapSampler()
	index := newArchiveMemoryIndex(t, vaultWith)
	peak := sampler.stop()
	runtime.GC()
	runtime.GC()
	withHeap := readHeapObjects()

	retainedDelta := uint64(0)
	if withHeap > baselineHeap {
		retainedDelta = withHeap - baselineHeap
	}
	t.Logf(
		"archive retained heap delta: %d bytes (%.1f MiB)",
		retainedDelta,
		float64(retainedDelta)/(1024*1024),
	)
	t.Logf("build peak live heap: %d bytes (%.1f MiB)", peak, float64(peak)/(1024*1024))
	if retainedDelta > archiveMemoryMaxRetained {
		t.Fatalf(
			"archive retained heap delta %d bytes exceeds %d bytes",
			retainedDelta,
			archiveMemoryMaxRetained,
		)
	}
	bar := buildPeakBaselineBytes * 60 / 100
	if peak > bar {
		t.Fatalf(
			"build peak %d bytes exceeds 60%% of baseline %d bytes (bar %d)",
			peak,
			buildPeakBaselineBytes,
			bar,
		)
	}

	items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
	t.Logf("query row count: %d", len(items))
	assertArchiveMemoryRows(t, items)
	if got := len(index.ArchivedEntries()); got != archiveMemoryPages {
		t.Fatalf("archive table holds %d entries, want %d", got, archiveMemoryPages)
	}

	listBody := serveTaskList(t, vaultWith, index)
	assertArchiveMemoryList(t, listBody)

	indexWithout := newArchiveMemoryIndex(t, vaultWithout)
	if got := len(indexWithout.ArchivedEntries()); got != 0 {
		t.Fatalf("bare fixture archive table holds %d entries, want 0", got)
	}
	bareItems, _, _ := indexWithout.QueryTasks(context.Background(), vaultapi.TaskFilter{})
	assertArchiveMemoryRows(t, bareItems)
	bareListBody := serveTaskList(t, vaultWithout, indexWithout)
	assertArchiveMemoryList(t, bareListBody)
	if normalizedArchiveMemoryListBody(t, listBody) !=
		normalizedArchiveMemoryListBody(t, bareListBody) {
		t.Fatalf(
			"list body differs with archive pages: with=%s without=%s",
			normalizedArchiveMemoryListBody(t, listBody),
			normalizedArchiveMemoryListBody(t, bareListBody),
		)
	}
}

// archiveMemoryFixtures creates the two throwaway vaults and registers their
// cleanup.
func archiveMemoryFixtures(t *testing.T) (string, string) {
	t.Helper()
	vaultWithout, err := os.MkdirTemp("", "vault-api-archive-memory-bare")
	if err != nil {
		t.Fatalf("mkdtemp bare: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(vaultWithout) })
	vaultWith, err := os.MkdirTemp("", "vault-api-archive-memory-full")
	if err != nil {
		t.Fatalf("mkdtemp full: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(vaultWith) })
	writeArchiveMemoryFixture(t, vaultWithout, false)
	writeArchiveMemoryFixture(t, vaultWith, true)
	return vaultWithout, vaultWith
}

// assertArchiveMemoryRows checks the query returns only the live rows.
func assertArchiveMemoryRows(t *testing.T, items []vaultapi.TaskItem) {
	t.Helper()
	if len(items) != archiveMemoryLivePages {
		t.Fatalf("query returned %d rows, want %d", len(items), archiveMemoryLivePages)
	}
	for _, item := range items {
		if strings.HasPrefix(item.Title, archiveMemoryTitlePrefix) ||
			strings.Contains(item.Path, "/archive/") {
			t.Fatalf("archived page leaked into live rows: title=%q path=%q", item.Title, item.Path)
		}
	}
}

// assertArchiveMemoryList checks the list response holds no archived title or
// path.
func assertArchiveMemoryList(t *testing.T, body []byte) {
	t.Helper()
	if strings.Contains(string(body), archiveMemoryTitlePrefix) {
		t.Fatalf("list response contains an archived page title")
	}
	if strings.Contains(string(body), "archive/") {
		t.Fatalf("list response contains an archived path")
	}
}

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
