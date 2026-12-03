// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/golang/glog"
)

// buildRoot reports the directory the in-flight build reads. It is set under
// buildMu by buildLocked and cleared when that build returns, so every caller is
// a builder that already holds the lock.
func (i *Index) root() string {
	if i.buildRoot != "" {
		return i.buildRoot
	}
	return i.cfg.VaultPath
}

// buildRootFor returns the directory a build should read, plus a cleanup for it.
// When the vault is a git working tree at a resolvable HEAD the pages are
// exported from that commit into a temporary directory, so the build reads the
// commit rather than whatever the working tree currently holds; the cleanup
// removes the export. It falls back to the live working tree — with no cleanup —
// when the vault has no resolvable HEAD, git is unavailable, or the export fails,
// which is what keeps a local run against a plain directory working.
func (i *Index) buildRootFor(head string) (string, func()) {
	if head == "" {
		return i.cfg.VaultPath, nil
	}
	dir, err := exportCommit(i.cfg.VaultPath, head, i.cfg.TasksDir, i.cfg.GoalsDir, i.cfg.TopicsDir)
	if err != nil {
		// Falling back is correct but must never be silent: a build from the live
		// tree is the case the stability guard exists to check, and an operator
		// reading a divergence needs to know which source produced it.
		glog.Warningf("index build reads the live working tree: cannot export HEAD %s: %v", head, err)
		return i.cfg.VaultPath, nil
	}
	return dir, func() {
		if err := os.RemoveAll(dir); err != nil {
			glog.Warningf("index build snapshot cleanup failed for %s: %v", dir, err)
		}
	}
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
		return "", &exportError{err: os.ErrNotExist, stderr: "none of the page directories exist at " + head}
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
		if err := os.MkdirAll(filepath.Join(dir, pageDir), 0o755); err != nil {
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
			return &exportError{err: os.ErrInvalid, stderr: "entry outside the export root: " + header.Name}
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		file, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		if _, err := io.Copy(file, reader); err != nil {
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
