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

package kandojob

import (
	"context"
	"errors"

	"github.com/kanisterio/errkit"

	"github.com/kanisterio/kanister/pkg/kopia/direct"
)

func (j *Job) checkVolume() error {
	if j.Config.Kopia == nil || j.Config.Volume == nil {
		return errkit.New("The settings of the volume or of Kopia are missing")
	}
	return nil
}

// saveVolume saves the files on a volume.
func (j *Job) saveVolume(ctx context.Context) (*Result, error) {
	if err := j.checkVolume(); err != nil {
		return nil, err
	}
	rep, err := j.openRepository(ctx, ReasonUploadFailed)
	if err != nil {
		return nil, err
	}
	defer rep.Close(context.WithoutCancel(ctx)) //nolint:errcheck // Everything is stored already.
	c := j.Config
	snapshot, err := rep.SaveFolder(ctx, c.Volume.Source, c.Kopia.tags(), c.Volume.Folder)
	var unreadable *direct.UnreadableError
	switch {
	case err == nil:
		return &Result{Path: c.Path, Size: snapshot.Size, Snapshot: snapshot.ID}, nil
	case ctx.Err() == nil && errors.As(err, &unreadable):
		return nil, &Failure{Reason: ReasonFilesUnreadable, Err: err, Files: unreadable.Files}
	default:
		return nil, &Failure{Reason: ReasonUploadFailed, Err: err}
	}
}

// restoreVolume writes the files of a snapshot to a volume.
func (j *Job) restoreVolume(ctx context.Context) (*Result, error) {
	if err := j.checkVolume(); err != nil {
		return nil, err
	}
	rep, err := j.openRepository(ctx, ReasonDownloadFailed)
	if err != nil {
		return nil, err
	}
	defer rep.Close(context.WithoutCancel(ctx)) //nolint:errcheck // Nothing was changed.
	size, err := rep.RestoreFolder(ctx, j.Config.Kopia.Snapshot, j.Config.Volume.Folder)
	var writeErr *direct.WriteError
	switch {
	case err == nil:
		return &Result{Path: j.Config.Path, Size: size, Snapshot: j.Config.Kopia.Snapshot}, nil
	case errors.As(err, &writeErr):
		failure := &Failure{Reason: ReasonFilesNotRestored, Err: err}
		if writeErr.File != "" {
			failure.Files = []string{writeErr.File}
		}
		return nil, failure
	default:
		return nil, &Failure{Reason: ReasonDownloadFailed, Err: err}
	}
}
