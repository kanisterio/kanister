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
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/kanisterio/errkit"
	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/virtualfs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/upload"
)

const (
	// streamFile is the name of the only file in the snapshot of a stream.
	streamFile = "stream"
	// tagPrefix is what Kopia puts before the names of tags.
	tagPrefix = "tag:"

	purpose = "Kanister job"

	// maxNamedFiles is how many unreadable files an error names.
	maxNamedFiles = 5
)

// ErrNoSnapshot is returned if a snapshot doesn't exist.
var ErrNoSnapshot = errors.New("there is no such snapshot")

// Snapshot is a snapshot that was saved.
type Snapshot struct {
	ID string
	// Size is the number of bytes in all files.
	Size int64
}

// SaveStream saves everything from r as a snapshot with one file. If r fails, no
// snapshot is saved.
func (r *Repository) SaveStream(ctx context.Context, source string, tags map[string]string, in io.Reader) (*Snapshot, error) {
	entry := virtualfs.StreamingFileFromReader(streamFile, io.NopCloser(in))
	return r.save(ctx, source, tags, virtualfs.NewStaticDirectory(streamFile, []fs.Entry{entry}), nil)
}

func (r *Repository) save(ctx context.Context, source string, tags map[string]string, root fs.Directory, ignore []string) (*Snapshot, error) {
	options := r.ClientOptions()
	info := snapshot.SourceInfo{UserName: options.Username, Host: options.Hostname, Path: path.Clean("/" + source)}
	var saved *Snapshot
	err := repo.WriteSession(ctx, r.Repository, repo.WriteSessionOptions{Purpose: purpose}, func(ctx context.Context, w repo.RepositoryWriter) error {
		previous, err := lastComplete(ctx, w, info)
		if err != nil {
			return err
		}
		policies, err := strictPolicies(ctx, w, info, ignore)
		if err != nil {
			return err
		}
		uploader := upload.NewUploader(w)
		// A checkpoint is a snapshot that would stay if the run failed.
		uploader.CheckpointInterval = 0
		m, err := uploader.Upload(ctx, root, policies, info, previous...)
		if err != nil {
			return errkit.Wrap(err, "Failed to upload the snapshot")
		}
		if err := r.withStorageFailure(complete(m)); err != nil {
			return err
		}
		m.Description = "Kanister backup"
		m.Tags = map[string]string{}
		for name, value := range tags {
			m.Tags[tagPrefix+name] = value
		}
		id, err := snapshot.SaveSnapshot(ctx, w, m)
		if err != nil {
			return errkit.Wrap(err, "Failed to save the snapshot")
		}
		saved = &Snapshot{ID: string(id), Size: m.Stats.TotalFileSize}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return saved, nil
}

// complete returns an error if a snapshot doesn't have everything. Kopia reports
// that only inside of the manifest.
func complete(m *snapshot.Manifest) error {
	if m.IncompleteReason != "" {
		return errkit.New("The snapshot is incomplete: " + m.IncompleteReason)
	}
	if m.RootEntry == nil || m.RootEntry.DirSummary == nil {
		return errkit.New("The snapshot has no summary")
	}
	summary := m.RootEntry.DirSummary
	failed := summary.FatalErrorCount + summary.IgnoredErrorCount
	if failed == 0 {
		return nil
	}
	unreadable := &UnreadableError{Count: failed}
	for _, f := range summary.FailedEntries {
		if len(unreadable.Files) < maxNamedFiles {
			unreadable.Files = append(unreadable.Files, f.EntryPath)
			unreadable.errors = append(unreadable.errors, f.Error)
		}
	}
	return unreadable
}

// UnreadableError says that files couldn't be read, and so weren't saved.
type UnreadableError struct {
	Count int
	// Files has the names of the first few files.
	Files  []string
	errors []string
}

func (e *UnreadableError) Error() string {
	details := make([]string, len(e.Files))
	for i := range e.Files {
		details[i] = fmt.Sprintf("%s (%s)", e.Files[i], e.errors[i])
	}
	return fmt.Sprintf("%d files couldn't be read: %s", e.Count, strings.Join(details, ", "))
}

// withStorageFailure finds out whether the files or the storage caused an error,
// because Kopia reports both for a file.
func (r *Repository) withStorageFailure(err error) error {
	var unreadable *UnreadableError
	if r.storage == nil || !errors.As(err, &unreadable) {
		return err
	}
	failure := r.storage.lastFailure()
	if failure == nil {
		return err
	}
	for _, e := range unreadable.errors {
		if strings.Contains(e, failure.Error()) {
			return errors.Join(ErrStorage, failure)
		}
	}
	return err
}

// strictPolicies returns the policies of the repository without the ones that
// leave out files. Even the defaults of Kopia do that, for example if a folder has
// a file with the name .kopiaignore, and the snapshot looks complete anyway.
func strictPolicies(ctx context.Context, rep repo.Repository, info snapshot.SourceInfo, ignore []string) (*policy.Tree, error) {
	tree, err := policy.TreeForSource(ctx, rep, info)
	if err != nil {
		return nil, errkit.Wrap(err, "Failed to read the policies of the repository")
	}
	strict := *tree.EffectivePolicy()
	strict.FilesPolicy = policy.FilesPolicy{IgnoreRules: ignore, IgnoreCacheDirectories: policy.NewOptionalBool(false)}
	strict.ErrorHandlingPolicy = policy.ErrorHandlingPolicy{
		IgnoreFileErrors:      policy.NewOptionalBool(false),
		IgnoreDirectoryErrors: policy.NewOptionalBool(false),
		// These are sockets, pipes and devices, which have no content.
		IgnoreUnknownTypes: policy.NewOptionalBool(true),
	}
	return policy.BuildTree(map[string]*policy.Policy{".": &strict}, policy.DefaultPolicy), nil
}

func lastComplete(ctx context.Context, rep repo.Repository, info snapshot.SourceInfo) ([]*snapshot.Manifest, error) {
	all, err := snapshot.ListSnapshots(ctx, rep, info)
	if err != nil {
		return nil, errkit.Wrap(err, "Failed to list the snapshots")
	}
	var last *snapshot.Manifest
	for _, m := range all {
		if m.IncompleteReason == "" && (last == nil || m.StartTime.After(last.StartTime)) {
			last = m
		}
	}
	if last == nil {
		return nil, nil
	}
	return []*snapshot.Manifest{last}, nil
}

func (r *Repository) load(ctx context.Context, id string) (*snapshot.Manifest, error) {
	m, err := snapshot.LoadSnapshot(ctx, r.Repository, manifest.ID(id))
	if errors.Is(err, snapshot.ErrSnapshotNotFound) {
		return nil, ErrNoSnapshot
	}
	return m, err
}

// OpenStream returns the content of a snapshot from SaveStream.
func (r *Repository) OpenStream(ctx context.Context, id string) (io.ReadCloser, error) {
	m, err := r.load(ctx, id)
	if err != nil {
		return nil, err
	}
	root, err := snapshotfs.SnapshotRoot(r.Repository, m)
	if err != nil {
		return nil, errkit.Wrap(err, "Failed to open the snapshot")
	}
	entry, err := snapshotfs.GetNestedEntry(ctx, root, []string{streamFile})
	if err != nil {
		return nil, errkit.Wrap(err, "The snapshot isn't one of a stream")
	}
	file, ok := entry.(object.HasObjectID)
	if _, isFile := entry.(fs.File); !ok || !isFile {
		return nil, errkit.New("The snapshot isn't one of a stream")
	}
	return r.OpenObject(ctx, file.ObjectID())
}

// Delete deletes a snapshot. It isn't an error if it doesn't exist.
func (r *Repository) Delete(ctx context.Context, id string) error {
	if _, err := r.load(ctx, id); err != nil {
		if errors.Is(err, ErrNoSnapshot) {
			return nil
		}
		return err
	}
	return r.delete(ctx, []manifest.ID{manifest.ID(id)})
}

// DeleteTagged deletes all snapshots with a tag.
func (r *Repository) DeleteTagged(ctx context.Context, tag, value string) error {
	ids, err := snapshot.ListSnapshotManifests(ctx, r.Repository, nil, map[string]string{tagPrefix + tag: value})
	if err != nil {
		return errkit.Wrap(err, "Failed to list the snapshots")
	}
	return r.delete(ctx, ids)
}

func (r *Repository) delete(ctx context.Context, ids []manifest.ID) error {
	return repo.WriteSession(ctx, r.Repository, repo.WriteSessionOptions{Purpose: purpose}, func(ctx context.Context, w repo.RepositoryWriter) error {
		for _, id := range ids {
			if err := w.DeleteManifest(ctx, id); err != nil {
				return errkit.Wrap(err, "Failed to delete the snapshot")
			}
		}
		return nil
	})
}
