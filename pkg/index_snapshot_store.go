// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"bufio"
	"context"
	"encoding/gob"
	stderrors "errors"
	"os"
	"path/filepath"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"
)

//counterfeiter:generate -o ../mocks/index-snapshot-store.go --fake-name IndexSnapshotStore . IndexSnapshotStore

// IndexSnapshotStore persists one vault's index across restarts.
type IndexSnapshotStore interface {
	// Load returns the persisted snapshot, or nil and no error when none exists.
	// A snapshot whose header does not validate for this index is rejected before
	// its rows are decoded.
	Load(ctx context.Context, index *Index, build string) (*IndexSnapshot, error)
	// Save replaces the persisted snapshot atomically: a reader sees the previous
	// file or the new one, never a partial write.
	Save(ctx context.Context, snap *IndexSnapshot) error
	// Remove deletes the persisted snapshot, so a rejected file is not re-read and
	// re-rejected on every restart.
	Remove(ctx context.Context) error
}

// NewFileIndexSnapshotStore stores the snapshot of vaultName as one file in dir.
// An empty dir disables persistence: Load finds nothing and Save writes nothing.
func NewFileIndexSnapshotStore(dir string, vaultName string) IndexSnapshotStore {
	if dir == "" {
		return noopIndexSnapshotStore{}
	}
	return &fileIndexSnapshotStore{
		dir:  dir,
		path: filepath.Join(dir, snapshotFileName(vaultName)),
	}
}

type fileIndexSnapshotStore struct {
	dir  string
	path string
}

func (s *fileIndexSnapshotStore) Load(
	ctx context.Context,
	index *Index,
	build string,
) (*IndexSnapshot, error) {
	file, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errors.Wrapf(ctx, err, "open index snapshot %s", s.path)
	}
	defer file.Close()
	decoder := gob.NewDecoder(bufio.NewReader(file))
	var snap IndexSnapshot
	if err := decoder.Decode(&snap.Header); err != nil {
		return nil, errors.Wrapf(ctx, ErrSnapshotRejected, "decode header of %s: %v", s.path, err)
	}
	if err := index.ValidateSnapshotHeader(ctx, snap.Header, build); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&snap.Body); err != nil {
		return nil, errors.Wrapf(ctx, ErrSnapshotRejected, "decode body of %s: %v", s.path, err)
	}
	return &snap, nil
}

func (s *fileIndexSnapshotStore) Save(ctx context.Context, snap *IndexSnapshot) error {
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return errors.Wrapf(ctx, err, "create snapshot dir %s", s.dir)
	}
	tmp, err := os.CreateTemp(s.dir, filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return errors.Wrapf(ctx, err, "create temp snapshot in %s", s.dir)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	writer := bufio.NewWriterSize(tmp, 1<<20)
	encoder := gob.NewEncoder(writer)
	if err := encoder.Encode(&snap.Header); err != nil {
		return errors.Wrapf(ctx, err, "encode snapshot header")
	}
	if err := encoder.Encode(&snap.Body); err != nil {
		return errors.Wrapf(ctx, err, "encode snapshot body")
	}
	if err := writer.Flush(); err != nil {
		return errors.Wrapf(ctx, err, "flush snapshot")
	}
	if err := tmp.Sync(); err != nil {
		return errors.Wrapf(ctx, err, "sync snapshot")
	}
	if err := tmp.Close(); err != nil {
		return errors.Wrapf(ctx, err, "close snapshot")
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return errors.Wrapf(ctx, err, "rename snapshot to %s", s.path)
	}
	committed = true
	// Sync the directory so the rename itself is durable, not only the file's
	// contents: a crash after this returns must not leave the old entry.
	if dir, err := os.Open(s.dir); err == nil {
		syncErr := dir.Sync()
		_ = dir.Close()
		if syncErr != nil {
			return errors.Wrapf(ctx, syncErr, "sync snapshot dir %s", s.dir)
		}
	}
	return nil
}

func (s *fileIndexSnapshotStore) Remove(ctx context.Context) error {
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		return errors.Wrapf(ctx, err, "remove snapshot %s", s.path)
	}
	return nil
}

type noopIndexSnapshotStore struct{}

func (noopIndexSnapshotStore) Load(context.Context, *Index, string) (*IndexSnapshot, error) {
	return nil, nil
}

func (noopIndexSnapshotStore) Save(context.Context, *IndexSnapshot) error { return nil }

func (noopIndexSnapshotStore) Remove(context.Context) error { return nil }

// WarmOrBuild publishes the index from the persisted snapshot when one validates
// and catches up, and with a full build otherwise. It never fails the caller on a
// snapshot problem: every rejection is logged with its reason, the file is
// removed, and the full build runs — the behaviour of a process with no snapshot.
// The returned error is the full build's, exactly as Build's would be.
//
// A snapshot another build wrote in the same layout is served too, and the index
// then reports it through StaleBuild: the caller owes it a RebuildStale.
func WarmOrBuild(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	snapshots IndexSnapshotStore,
	build string,
) error {
	// No build identity means persistence is disabled for this binary, not that the
	// snapshot is wrong: leave the file alone so the next stamped build still finds
	// it. Deleting here would let one unstamped start (a -buildvcs=false image)
	// destroy the state a properly built instance wrote.
	if build == "" {
		return index.Build(ctx, store)
	}
	start := time.Now()
	snap, err := snapshots.Load(ctx, index, build)
	if err == nil && snap != nil {
		applied, warmErr := index.WarmStart(ctx, store, snap, build)
		if warmErr == nil {
			glog.Infof(
				"index snapshot loaded for %s at %s, catch-up applied %d page(s), took=%s",
				index.cfg.VaultName,
				snap.Header.IndexedHead,
				applied,
				time.Since(start).Round(time.Millisecond),
			)
			if stale := index.StaleBuild(); stale != "" {
				glog.Infof(
					"index snapshot for %s was written by build %q, this is %q: "+
						"serving it until a full rebuild replaces it",
					index.cfg.VaultName,
					stale,
					build,
				)
			}
			return nil
		}
		err = warmErr
	}
	if err != nil {
		logSnapshotDiscard(index.cfg.VaultName, err)
		if IsSnapshotRejected(err) {
			if removeErr := snapshots.Remove(ctx); removeErr != nil {
				glog.Warningf(
					"index snapshot remove failed for %s: %v",
					index.cfg.VaultName,
					removeErr,
				)
			}
		}
	}
	return index.Build(ctx, store)
}

// SaveSnapshotIfChanged writes the index's snapshot when its published state
// moved since last. It returns the key now persisted, so the caller passes it
// back on the next call. A failed save is logged and retried on the next call:
// persistence is an optimisation, and a missing snapshot only costs a cold start.
func SaveSnapshotIfChanged(
	ctx context.Context,
	index *Index,
	snapshots IndexSnapshotStore,
	build string,
	last IndexSnapshotKey,
) IndexSnapshotKey {
	if index.SnapshotKey() == last {
		return last
	}
	snap, key, ok := index.ExportSnapshot(build, time.Now())
	if !ok {
		return last
	}
	if err := snapshots.Save(ctx, snap); err != nil {
		if !stderrors.Is(err, context.Canceled) {
			glog.Warningf("index snapshot save failed for %s: %v", index.cfg.VaultName, err)
		}
		return last
	}
	glog.V(2).Infof("index snapshot saved for %s at %s", index.cfg.VaultName, key.indexedHead)
	return key
}
