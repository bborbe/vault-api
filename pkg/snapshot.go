// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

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

// buildRootFor returns the directory a build should read, plus a cleanup for it.
// When the vault is a git working tree at a resolvable HEAD the pages are
// exported from that commit into a temporary directory, so the build reads the
// commit rather than whatever the working tree currently holds; the cleanup
// removes the export. It falls back to the live working tree — with no cleanup —
// when the vault has no resolvable HEAD, git is unavailable, or the export keeps
// failing, which is what keeps a local run against a plain directory working.
//
// The third return is the export failure, or nil when an export succeeded. The
// caller stores it on the index so /readiness can name it.
func (i *Index) buildRootFor(ctx context.Context, head string) (string, func(), *exportFailure) {
	if head == "" {
		return i.cfg.VaultPath, nil, nil
	}
	attemptHead := head
	var failure *exportFailure
	for attempt := 0; attempt < exportAttempts; attempt++ {
		if attempt > 0 {
			// A cancelled build must not spend its retries: the caller is shutting
			// down or has already answered, and a fresh build will follow.
			select {
			case <-ctx.Done():
				return i.cfg.VaultPath, nil, &exportFailure{head: attemptHead, err: ctx.Err()}
			case <-time.After(exportRetryBackoff):
			}
			// The ref is the likeliest thing to have moved, and re-resolving it is
			// what makes the retry succeed: exporting the commit HEAD no longer
			// names is the build publishIfUnmoved would abandon anyway.
			if current := ResolveHead(i.cfg.VaultPath); current != "" {
				attemptHead = current
			}
		}
		dir, err := exportCommit(
			i.cfg.VaultPath,
			attemptHead,
			i.cfg.TasksDir,
			i.cfg.GoalsDir,
			i.cfg.TopicsDir,
		)
		if err == nil {
			return dir, func() {
				if err := os.RemoveAll(dir); err != nil {
					glog.Warningf("index build snapshot cleanup failed for %s: %v", dir, err)
				}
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
	return i.cfg.VaultPath, nil, failure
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
// directory and returns it. The export goes through the tar format rather than
// `git archive | tar -x` so the service needs no tar binary: git is already in
// the image, and one process is easier to bound and to fail.
func exportCommit(vaultPath, head string, dirs ...string) (string, error) {
	// git archive refuses the whole call when one pathspec matches nothing, so the
	// directories that exist in the commit are resolved first. A vault whose task
	// directory is absent at this commit is a configuration error, not an empty
	// index, so it is reported rather than exported as nothing.
	present, err := commitDirs(vaultPath, head, dirs...)
	if err != nil {
		return "", err
	}
	if len(present) == 0 {
		return "", &exportError{
			err:    os.ErrNotExist,
			stderr: "none of the page directories exist at " + head,
		}
	}
	args := append([]string{"-C", vaultPath, "archive", "--format=tar", head, "--"}, present...)
	cmd := exec.Command("git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", &exportError{err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	dir, err := os.MkdirTemp("", "vault-api-build-")
	if err != nil {
		return "", err
	}
	if err := untar(bytes.NewReader(out), dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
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
			_ = os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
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

// untar extracts a tar stream into dir, refusing entries that would escape it.
func untar(r io.Reader, dir string) error {
	reader := tar.NewReader(r)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.Clean("/"+header.Name))
		if !strings.HasPrefix(target, filepath.Clean(dir)+string(os.PathSeparator)) &&
			target != filepath.Clean(dir) {
			return &exportError{
				err:    os.ErrInvalid,
				stderr: "entry outside the export root: " + header.Name,
			}
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		file, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		// CopyN, not Copy: tar.Reader already bounds the entry to header.Size, so
		// the two are equivalent here, and the explicit length keeps the copy
		// bounded from the reader's own metadata.
		if _, err := io.CopyN(file, reader, header.Size); err != nil {
			_ = file.Close()
			return err
		}
		if err := file.Close(); err != nil {
			return err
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
