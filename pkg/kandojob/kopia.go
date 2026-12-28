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
	"io"
	"os"

	"github.com/kanisterio/errkit"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/kopia/direct"
	"github.com/kanisterio/kanister/pkg/location"
)

const (
	// TagJob and TagActionSet are the tags of the snapshots.
	TagJob       = "kanister-job"
	TagActionSet = "kanister-actionset"
)

// kopiaStore keeps backups as Kopia snapshots.
type kopiaStore struct {
	job *Job
}

// openRepository opens the repository. storageReason is what to report if the
// storage is the problem, and not the repository.
func (j *Job) openRepository(ctx context.Context, storageReason Reason) (*direct.Repository, error) {
	creds, err := ReadCredentials(j.CredentialsPath)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(j.CacheDir, "kopia-")
	if err != nil {
		return nil, errkit.Wrap(err, "Failed to create a folder for Kopia")
	}
	options := direct.Options{
		Password: creds.KopiaPassword,
		Dir:      dir,
		ReadOnly: j.Config.Operation == OperationRestore,
		Create:   j.Config.Operation == OperationBackup,
	}
	rep, err := j.connect(ctx, creds, options)
	switch {
	case errors.Is(err, direct.ErrStorage):
		return nil, &Failure{Reason: storageReason, Err: err}
	case err != nil:
		return nil, &Failure{Reason: ReasonRepositoryUnavailable, Err: err}
	}
	return rep, nil
}

func (j *Job) connect(ctx context.Context, creds *Credentials, options direct.Options) (*direct.Repository, error) {
	l := j.Config.Location
	if l.Type == crv1alpha1.LocationTypeKopia {
		return direct.OpenServer(ctx, direct.Server{
			URL:      l.Endpoint,
			Username: j.Config.Kopia.Username,
			Hostname: j.Config.Kopia.Hostname,
			Cert:     creds.KopiaCert,
		}, options)
	}
	pc, err := location.ProviderConfig(l, j.Config.SkipSSLVerify)
	if err != nil {
		return nil, err
	}
	return direct.Open(ctx, &direct.Location{
		Provider: pc,
		Bucket:   l.Bucket,
		Path:     location.ObjectName(l, j.Config.Path),
		Secret:   j.storageSecret,
	}, options)
}

// tags returns the tags of a new snapshot.
func (k *Kopia) tags() map[string]string {
	tags := map[string]string{TagJob: k.Job}
	if k.ActionSet != "" {
		tags[TagActionSet] = k.ActionSet
	}
	return tags
}

func (s *kopiaStore) save(ctx context.Context, r io.Reader) (*Result, error) {
	rep, err := s.job.openRepository(ctx, ReasonUploadFailed)
	if err != nil {
		return nil, err
	}
	defer rep.Close(context.WithoutCancel(ctx)) //nolint:errcheck // Everything is stored already.
	config := s.job.Config
	snapshot, err := rep.SaveStream(ctx, config.Path, config.Kopia.tags(), r)
	if err != nil {
		return nil, err
	}
	return &Result{Path: config.Path, Size: snapshot.Size, Snapshot: snapshot.ID}, nil
}

func (s *kopiaStore) open(ctx context.Context) (io.ReadCloser, error) {
	rep, err := s.job.openRepository(ctx, ReasonDownloadFailed)
	if err != nil {
		return nil, err
	}
	r, err := rep.OpenStream(ctx, s.job.Config.Kopia.Snapshot)
	if err != nil {
		return nil, errors.Join(err, rep.Close(ctx))
	}
	return &repositoryReader{ReadCloser: r, repository: rep}, nil
}

// repositoryReader closes the repository after the stream.
type repositoryReader struct {
	io.ReadCloser
	repository *direct.Repository
}

func (r *repositoryReader) Close() error {
	return errors.Join(r.ReadCloser.Close(), r.repository.Close(context.Background()))
}

func (j *Job) delete(ctx context.Context) (*Result, error) {
	k := j.Config.Kopia
	if k == nil || k.Snapshot == "" && k.Job == "" {
		return nil, errkit.New("Only a Kopia snapshot can be deleted")
	}
	rep, err := j.openRepository(ctx, ReasonDeleteFailed)
	if errors.Is(err, direct.ErrNoRepository) && k.Snapshot == "" {
		// The failed job didn't even get as far as creating it.
		return &Result{Path: j.Config.Path}, nil
	}
	if err != nil {
		return nil, err
	}
	if k.Snapshot != "" {
		err = rep.Delete(ctx, k.Snapshot)
	} else {
		err = rep.DeleteTagged(ctx, TagJob, k.Job)
	}
	if err = errors.Join(err, rep.Close(context.WithoutCancel(ctx))); err != nil {
		return nil, &Failure{Reason: ReasonDeleteFailed, Err: err}
	}
	return &Result{Path: j.Config.Path, Snapshot: k.Snapshot}, nil
}
