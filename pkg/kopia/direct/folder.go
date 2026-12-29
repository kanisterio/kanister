// Copyright 2026 The Kanister Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package direct

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/kanisterio/errkit"
	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/snapshot/restore"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"golang.org/x/sys/unix"
)

const (
	// lostAndFound is a folder that file systems such as ext4 create.
	lostAndFound = "lost+found"

	restoreWorkers = 8
)

// WriteError says that a file couldn't be written, or that it couldn't get its
// owner or permissions. The snapshot itself is readable.
type WriteError struct {
	// File is relative to the folder.
	File string
	Err  error
}

func (e *WriteError) Error() string { return "the files couldn't be written: " + e.Err.Error() }

func (e *WriteError) Unwrap() error { return e.Err }

// SaveFolder saves all files below a folder as a snapshot. It fails if it can't read
// all of them. Kopia only uploads files that differ from those in the last complete
// snapshot of the same source.
func (r *Repository) SaveFolder(ctx context.Context, source string, tags map[string]string, folder string) (*Snapshot, error) {
	root, err := localfs.Directory(folder)
	if err != nil {
		return nil, errkit.Wrap(err, "Failed to open the folder")
	}
	var ignore []string
	// Only root can read this folder, and it isn't part of the app's data.
	if e, err := localfs.NewEntry(filepath.Join(folder, lostAndFound)); err == nil && e.IsDir() && e.Owner().UserID == 0 {
		ignore = []string{"/" + lostAndFound}
	}
	return r.save(ctx, source, tags, root, ignore)
}

// RestoreFolder writes the files of a snapshot to a folder, with their owners and
// permissions. It never replaces a file. It returns the size of all files.
func (r *Repository) RestoreFolder(ctx context.Context, id, folder string) (int64, error) {
	m, err := r.load(ctx, id)
	if err != nil {
		return 0, err
	}
	root, err := snapshotfs.SnapshotRoot(r.Repository, m)
	if err != nil {
		return 0, errkit.Wrap(err, "Failed to open the snapshot")
	}
	if _, ok := root.(fs.Directory); !ok {
		return 0, errkit.New("The snapshot isn't one of a folder")
	}
	output := &volumeOutput{FilesystemOutput: &restore.FilesystemOutput{TargetPath: folder, OverwriteDirectories: true}}
	if err := output.Init(ctx); err != nil {
		return 0, writeError(folder, err)
	}
	stats, err := restore.Entry(ctx, r.Repository, output, root, restore.Options{
		Parallel: restoreWorkers,
		// Kopia writes placeholders instead of the files that are deeper.
		RestoreDirEntryAtDepth: math.MaxInt32,
	})
	if err != nil {
		return 0, r.restoreError(folder, err)
	}
	if err := syncFolder(folder); err != nil {
		return 0, writeError(folder, err)
	}
	return stats.RestoredTotalFileSize, nil
}

// volumeOutput writes to a folder that is a whole volume.
type volumeOutput struct {
	*restore.FilesystemOutput
}

// FinishDirectory sets the owner and permissions of a folder, but not those of the
// volume itself. Only root can change these, and Kubernetes has already made sure
// that the group can write to it.
func (o *volumeOutput) FinishDirectory(ctx context.Context, relativePath string, e fs.Directory) error {
	if relativePath == "" {
		return nil
	}
	return o.FilesystemOutput.FinishDirectory(ctx, relativePath, e)
}

// CreateSymlink names the link in an error. For some of them, Kopia returns only the
// number that the system call has returned.
func (o *volumeOutput) CreateSymlink(ctx context.Context, relativePath string, e fs.Symlink) error {
	err := o.FilesystemOutput.CreateSymlink(ctx, relativePath, e)
	var number syscall.Errno
	if errors.As(err, &number) {
		return &os.PathError{Op: "symlink", Path: filepath.Join(o.TargetPath, filepath.FromSlash(relativePath)), Err: err}
	}
	return err
}

func (r *Repository) restoreError(folder string, err error) error {
	if r.storage != nil {
		if failure := r.storage.lastFailure(); failure != nil && strings.Contains(err.Error(), failure.Error()) {
			return errors.Join(ErrStorage, err)
		}
	}
	var pathErr *os.PathError
	var linkErr *os.LinkError
	if errors.As(err, &pathErr) || errors.As(err, &linkErr) {
		return writeError(folder, err)
	}
	return err
}

func writeError(folder string, err error) error {
	e := &WriteError{Err: err}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		if name, relErr := filepath.Rel(folder, pathErr.Path); relErr == nil {
			e.File = name
		}
	}
	return e
}

// syncFolder waits until everything is on the volume. Some file systems only find
// out then that something couldn't be stored.
func syncFolder(folder string) error {
	f, err := os.Open(folder)
	if err != nil {
		return err
	}
	defer f.Close() //nolint:errcheck
	return unix.Syncfs(int(f.Fd()))
}
