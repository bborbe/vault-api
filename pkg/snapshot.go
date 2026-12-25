// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/run"
	"github.com/golang/glog"
)

// exportAttempts is how many times one build tries to export before giving up
// and reading the live working tree. The failure this covers is a race, not a
// bad input: git-ai-sync commits every ~40 s while the export reads the object
// store, so the first attempt can lose to an object being written (EINTR) or to
// a ref that moved between the HEAD read and the export. Both clear on a retry.
//
// The retry matters far more than the one failed export suggests. A build that
// did not read an export is abandoned by publishIfUnmoved as soon as HEAD moves
// during its reads, and with the tree committing every ~40 s that is every
// build: the index never advances, every fresh read answers 503, and the caller
// keeps a stale reading. One transient export failure therefore does not degrade
// the service, it stops it — measured 2026-12-12, 67 minutes of failed reads.
const exportAttempts = 3

// exportRetryBackoff separates the attempts. It is short because the caller is
// inside a build that already takes seconds, and the condition being waited out
// is a single object write, not a restart.
const exportRetryBackoff = 500 * time.Millisecond

// exportFailure records why a build could not export, and which commit it tried.
// It is returned rather than raised: the fallback to the live working tree is
// still correct, but the reason has to reach the readiness answer, because a
// caller reading a stale index otherwise cannot tell a slow rebuild from an
// export that has been failing for an hour.
type exportFailure struct {
	head string
	err  error
}

// buildRoot is what a build reads: the root directory, the cleanup that removes
// it (nil when the build reads the live working tree), and — for an export —
// the task pages already parsed from the export stream.
type buildRoot struct {
	path string
	// head is the commit actually exported (an export retry may re-resolve HEAD
	// to a newer commit than the one the caller asked for). Empty for a
	// live-working-tree root.
	head      string
	cleanup   func()
	taskPages *taskPageSet
}

// buildRootFor returns the root a build should read, plus its cleanup.
// When the vault is a git working tree at a resolvable HEAD the pages are
// exported from that commit, so the build reads the commit rather than whatever
// the working tree currently holds; the task pages stay in memory while the
// remaining page directories are written to a temporary directory and the
// cleanup removes it. It falls back to the live working tree — with no cleanup —
// when the vault has no resolvable HEAD, git is unavailable, or the export keeps
// failing, which is what keeps a local run against a plain directory working.
//
// The second return is the export failure, or nil when an export succeeded. The
// caller stores it on the index so /readiness can name it.
func (i *Index) buildRootFor(ctx context.Context, head string) (buildRoot, *exportFailure) {
	if head == "" {
		return buildRoot{path: i.cfg.VaultPath}, nil
	}
	attemptHead := head
	var failure *exportFailure
	for attempt := 0; attempt < exportAttempts; attempt++ {
		if attempt > 0 {
			// A cancelled build must not spend its retries: the caller is shutting
			// down or has already answered, and a fresh build will follow.
			select {
			case <-ctx.Done():
				return buildRoot{path: i.cfg.VaultPath}, &exportFailure{
					head: attemptHead,
					err:  ctx.Err(),
				}
			case <-time.After(exportRetryBackoff):
			}
			// The ref is the likeliest thing to have moved, and re-resolving it is
			// what makes the retry succeed: exporting the commit HEAD no longer
			// names is the build publishIfUnmoved would abandon anyway.
			if current := ResolveHead(i.cfg.VaultPath); current != "" {
				attemptHead = current
			}
		}
		dir, taskPages, err := exportCommit(
			ctx,
			i.cfg.VaultPath,
			attemptHead,
			i.cfg.TasksDir,
			i.parseExportedTaskPage,
			i.cfg.TasksDir,
			i.cfg.GoalsDir,
			i.cfg.TopicsDir,
		)
		if err == nil {
			cleanupCtx := context.WithoutCancel(ctx)
			return buildRoot{
				path:      dir,
				head:      attemptHead,
				taskPages: taskPages,
				cleanup: func() {
					if err := removeExportTree(cleanupCtx, dir); err != nil {
						glog.Warningf("index build snapshot cleanup failed for %s: %v", dir, err)
					}
				},
			}, nil
		}
		failure = &exportFailure{head: attemptHead, err: err}
	}
	// Falling back is correct but must never be silent: a build from the live
	// tree is the case the stability guard exists to check, and an operator
	// reading a divergence needs to know which source produced it.
	glog.Warningf(
		"%s: cannot export HEAD %s: %v",
		ExportFailureLine(i.cfg.VaultName),
		failure.head,
		failure.err,
	)
	return buildRoot{path: i.cfg.VaultPath}, failure
}

// ExportFailureLine is the log token that names the vault whose index build
// could not export HEAD and fell back to the live working tree. It is a fixed
// shape so an operator and a probe can grep it, and it names the vault because
// the primary's /readiness answer carries only the primary's export_error: an
// attached vault's export failure is otherwise invisible outside this line.
func ExportFailureLine(vault string) string {
	return "vault=" + vault + " index build reads the live working tree"
}

// exportCommit writes the named paths of the given commit into a new temporary
// directory and returns it, plus the pages of captureDir parsed as they streamed. The
// export goes through the tar format rather than `git archive | tar -x` so the
// service needs no tar binary: git is already in the image, and one process is
// easier to bound and to fail.
func exportCommit(
	ctx context.Context,
	vaultPath, head, captureDir string,
	parse captureParseFunc,
	dirs ...string,
) (string, *taskPageSet, error) {
	// git archive refuses the whole call when one pathspec matches nothing, so the
	// directories that exist in the commit are resolved first. A vault whose task
	// directory is absent at this commit is a configuration error, not an empty
	// index, so it is reported rather than exported as nothing.
	present, err := commitDirs(vaultPath, head, dirs...)
	if err != nil {
		return "", nil, err
	}
	if len(present) == 0 {
		return "", nil, &exportError{
			err:    os.ErrNotExist,
			stderr: "none of the page directories exist at " + head,
		}
	}
	args := append([]string{"-C", vaultPath, "archive", "--format=tar", head, "--"}, present...)
	cmd := exec.Command("git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, err
	}
	if err := cmd.Start(); err != nil {
		return "", nil, &exportError{err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	dir, err := os.MkdirTemp("", "vault-api-build-")
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return "", nil, err
	}
	// The archive streams straight into the extraction: the tar bytes are never
	// held in memory, and git's archive pass overlaps the file writes instead of
	// running before them.
	var taskPages *taskPageSet
	if captureDir != "" && parse != nil {
		taskPages = newTaskPageSet(time.Now().UTC())
	}
	if err := untar(ctx, stdout, dir, captureDir, taskPages, parse); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = removeExportTree(context.WithoutCancel(ctx), dir)
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", nil, &exportError{err: err, stderr: msg}
		}
		return "", nil, err
	}
	if err := waitArchive(cmd, stdout); err != nil {
		_ = removeExportTree(context.WithoutCancel(ctx), dir)
		return "", nil, &exportError{err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	// git does not carry an empty directory, so a configured page directory with no
	// pages at this commit would be missing from the export. The builders treat a
	// missing directory as an error (it is one on a live tree), so the expected
	// shape is restored here rather than weakening that check.
	for _, pageDir := range dirs {
		if pageDir == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Join(dir, pageDir), 0o750); err != nil {
			_ = removeExportTree(context.WithoutCancel(ctx), dir)
			return "", nil, err
		}
	}
	if taskPages != nil {
		taskPages.finish()
	}
	return dir, taskPages, nil
}

// waitArchive waits for the git archive process once the tar reader has stopped
// at the end-of-archive marker. The marker is not the end of the process's
// output: git still writes the trailer padding after it, and the tar reader has
// already stopped reading. Waiting without draining deadlocks as soon as that
// padding fills the pipe — git blocks in write(), Wait blocks for git to exit.
// Measured 2026-12-18 on the 37k-page openclaw vault: the pod sat in cmd.Wait()
// with git in pipe_write and never opened its boot gate. The bytes after the
// marker are only padding, so draining the rest of the stream lets git finish
// and exit normally.
func waitArchive(cmd *exec.Cmd, stdout io.Reader) error {
	if _, err := io.Copy(io.Discard, stdout); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	return cmd.Wait()
}

// commitDirs returns the subset of dirs that exist as directories at the given
// commit. It exists because git archive treats a pathspec that matches nothing as
// a fatal error for the whole call.
func commitDirs(vaultPath, head string, dirs ...string) ([]string, error) {
	args := []string{"-C", vaultPath, "ls-tree", "-d", "--name-only", head, "--"}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		args = append(args, dir)
	}
	cmd := exec.Command("git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, &exportError{err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	present := make([]string, 0, len(dirs))
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			present = append(present, line)
		}
	}
	return present, nil
}

// untarWorkers bounds how many exported files are written at once. The work is
// I/O-bound — one parent check, open, write and close per page file, over ~16k
// files for a full vault — so one worker per CPU cuts the sequential pass by an
// order of magnitude while the number of open files stays bounded.
func untarWorkers() int {
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	return workers
}

// untarJob is one regular file entry copied out of the tar stream, ready to be
// written by a worker.
type untarJob struct {
	target string
	data   []byte
}

// untar extracts a tar stream into dir, refusing entries that would escape it.
// The stream is read on the calling goroutine (tar.Reader is sequential) and
// each entry's bytes are written by a bounded worker pool, so a full-vault
// export no longer serializes ~16k open/write/close cycles. Top-level page files
// under captureDir are parsed by a second worker pool as they arrive and their
// parsed results kept in taskPages instead of being written to disk: the task
// directory holds the bulk of a vault's files, materializing and deleting them
// was the dominant cold-start cost, and holding every page's bytes in memory
// until the whole export finished was the bulk of a rebuild's peak memory.
func untar(
	ctx context.Context,
	r io.Reader,
	dir, captureDir string,
	taskPages *taskPageSet,
	parse captureParseFunc,
) error {
	workers := untarWorkers()
	jobs := make(chan untarJob, workers*4)
	var captureJobs chan captureJob
	if taskPages != nil && parse != nil {
		captureJobs = make(chan captureJob, workers*4)
	}
	funcs := make([]run.Func, 0, workers*2+1)
	funcs = append(funcs, func(ctx context.Context) error {
		defer close(jobs)
		if captureJobs != nil {
			defer close(captureJobs)
		}
		return readTarEntries(ctx, r, dir, captureDir, taskPages, parse, jobs, captureJobs)
	})
	for w := 0; w < workers; w++ {
		funcs = append(funcs, writeWorker(jobs))
	}
	if captureJobs != nil {
		for w := 0; w < workers; w++ {
			funcs = append(funcs, captureWorker(dir, taskPages, parse, captureJobs))
		}
	}
	return run.CancelOnFirstErrorWait(ctx, funcs...)
}

// writeWorker returns the run.Func that writes extracted files from jobs.
func writeWorker(jobs <-chan untarJob) run.Func {
	return func(ctx context.Context) error {
		for {
			select {
			case <-ctx.Done():
				return errors.Wrap(ctx, ctx.Err(), "untar cancelled")
			case job, ok := <-jobs:
				if !ok {
					return nil
				}
				if err := writeTarEntry(job); err != nil {
					return err
				}
			}
		}
	}
}

// captureWorker returns the run.Func that parses captured task pages from
// captureJobs and records each result in taskPages.
func captureWorker(
	dir string,
	taskPages *taskPageSet,
	parse captureParseFunc,
	captureJobs <-chan captureJob,
) run.Func {
	return func(ctx context.Context) error {
		for {
			select {
			case <-ctx.Done():
				return errors.Wrap(ctx, ctx.Err(), "untar cancelled")
			case job, ok := <-captureJobs:
				if !ok {
					return nil
				}
				item, reason, state := parse(ctx, dir, job.name, job.content, taskPages.modified)
				taskPages.addParsed(parsedExportPage{
					name:   job.name,
					item:   item,
					reason: reason,
					state:  state,
				})
			}
		}
	}
}

// captureJob is one captured task page waiting for a parse worker.
type captureJob struct {
	name    string
	content []byte
}

// readTarEntries walks the tar stream, validates every entry's target and
// hands each regular file to the workers — or to taskPages when it is a
// top-level page file of captureDir. It owns the jobs channel's close.
func readTarEntries(
	ctx context.Context,
	r io.Reader,
	dir, captureDir string,
	taskPages *taskPageSet,
	parse captureParseFunc,
	jobs chan<- untarJob,
	captureJobs chan<- captureJob,
) error {
	reader := tar.NewReader(r)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := handleTarEntry(
			ctx,
			reader,
			header,
			dir,
			captureDir,
			taskPages,
			parse,
			jobs,
			captureJobs,
		); err != nil {
			return err
		}
	}
}

// handleTarEntry validates one tar entry's target and dispatches it: a top-level
// page file of captureDir goes to memory, an exact archive page under
// captureDir/archive/YYYY/MM/DD/ is written to the export root for the archive
// scan, any other nested or non-markdown file under captureDir is skipped, and
// every other regular file goes to the workers.
func handleTarEntry(
	ctx context.Context,
	reader *tar.Reader,
	header *tar.Header,
	dir, captureDir string,
	taskPages *taskPageSet,
	parse captureParseFunc,
	jobs chan<- untarJob,
	captureJobs chan<- captureJob,
) error {
	rel := filepath.Clean("/" + header.Name)
	target := filepath.Join(dir, rel)
	if !withinDir(dir, target) {
		return &exportError{
			err:    os.ErrInvalid,
			stderr: "entry outside the export root: " + header.Name,
		}
	}
	if header.Typeflag != tar.TypeReg {
		return nil
	}
	name, isCapture, isNested := classifyExportEntry(rel, captureDir)
	if isCapture {
		if taskPages == nil || parse == nil {
			return nil
		}
		data, err := readTarPayload(reader, header.Size)
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Wrap(ctx, ctx.Err(), "untar cancelled")
		case captureJobs <- captureJob{name: name, content: data}:
		}
		return nil
	}
	if isNested && !isArchivedExportEntry(rel, captureDir) {
		// Nested files under the captured directory are never listed by the task
		// build, so they are neither written nor retained — except archived task
		// pages, which the archive scan reads from the export root.
		return nil
	}
	// The payload is read into a buffer before a worker opens the file, so a
	// truncated stream fails the build without leaving a half-written page.
	data, err := readTarPayload(reader, header.Size)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return errors.Wrap(ctx, ctx.Err(), "untar cancelled")
	case jobs <- untarJob{target: target, data: data}:
	}
	return nil
}

// withinDir reports whether target is dir itself or a path beneath it.
func withinDir(dir, target string) bool {
	cleanDir := filepath.Clean(dir)
	return target == cleanDir ||
		strings.HasPrefix(target, cleanDir+string(os.PathSeparator))
}

// readTarPayload reads one entry's bytes from the tar stream.
func readTarPayload(reader *tar.Reader, size int64) ([]byte, error) {
	data := make([]byte, size)
	if _, err := io.ReadFull(reader, data); err != nil {
		return nil, err
	}
	return data, nil
}

// classifyExportEntry reports whether an export entry (its cleaned, leading-slash
// path) is a top-level markdown page file of captureDir (parsed as it streams),
// or a nested file under captureDir (skipped). Both are false when captureDir is
// empty or the entry belongs to another directory.
func classifyExportEntry(rel, captureDir string) (name string, isCapture, isNested bool) {
	if captureDir == "" {
		return "", false, false
	}
	prefix := filepath.Clean("/"+captureDir) + string(os.PathSeparator)
	if !strings.HasPrefix(rel, prefix) {
		return "", false, false
	}
	rest := strings.TrimPrefix(rel, prefix)
	if strings.ContainsRune(rest, os.PathSeparator) {
		return "", false, true
	}
	if !strings.HasSuffix(rest, ".md") {
		return "", false, true
	}
	return strings.TrimSuffix(rest, ".md"), true, false
}

// isArchivedExportEntry reports whether a nested export entry is an archived
// task page the archive scan reads, so the export must materialize it at its own
// relative path. Every other nested file under the captured directory stays
// skipped.
func isArchivedExportEntry(rel, captureDir string) bool {
	if captureDir == "" {
		return false
	}
	vaultRel := strings.TrimPrefix(filepath.ToSlash(rel), "/")
	_, _, ok := parseArchivePath(captureDir, vaultRel)
	return ok
}

// writeTarEntry writes one extracted file, creating its parent directory if
// needed.
func writeTarEntry(job untarJob) error {
	if err := os.MkdirAll(filepath.Dir(job.target), 0o750); err != nil {
		return err
	}
	file, err := os.OpenFile(job.target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(job.data); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// removeExportTree removes an export directory the way untar created it: every
// file in parallel, then the directories deepest first. os.RemoveAll walks and
// unlinks one entry at a time, which is the second half of the export cost.
func removeExportTree(ctx context.Context, dir string) error {
	var files []string
	var dirs []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return err
	}
	if err := removeFiles(ctx, files); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// removeFiles deletes the given files with a bounded worker pool. It uses the
// same pool size as untar because removal is the same per-file I/O shape.
func removeFiles(ctx context.Context, files []string) error {
	if len(files) == 0 {
		return nil
	}
	workers := untarWorkers()
	if workers > len(files) {
		workers = len(files)
	}
	jobs := make(chan string, len(files))
	for _, file := range files {
		jobs <- file
	}
	close(jobs)
	funcs := make([]run.Func, 0, workers)
	for w := 0; w < workers; w++ {
		funcs = append(funcs, func(ctx context.Context) error {
			return removeFileWorker(ctx, jobs)
		})
	}
	return run.CancelOnFirstErrorWait(ctx, funcs...)
}

// removeFileWorker drains the jobs channel, deleting each file. A file already
// gone is not an error: cleanup runs after the build and races nothing.
func removeFileWorker(ctx context.Context, jobs <-chan string) error {
	for {
		select {
		case <-ctx.Done():
			return errors.Wrap(ctx, ctx.Err(), "remove export cancelled")
		case file, ok := <-jobs:
			if !ok {
				return nil
			}
			if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
}

// exportError keeps git's stderr with the failure, so a log line names why the
// export failed instead of only "exit status 128".
type exportError struct {
	err    error
	stderr string
}

func (e *exportError) Error() string {
	if e.stderr == "" {
		return e.err.Error()
	}
	return e.err.Error() + ": " + e.stderr
}

func (e *exportError) Unwrap() error { return e.err }
