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
	"bufio"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/kanisterio/errkit"

	"github.com/kanisterio/kanister/pkg/datasocket"
	"github.com/kanisterio/kanister/pkg/location"
	"github.com/kanisterio/kanister/pkg/objectstore"
)

// shutdownGrace is how long a stream may continue after the pod is told to stop.
// By then the other container has ended, so there is nothing to wait for except
// the cleanup in the storage.
const shutdownGrace = 10 * time.Second

// Job runs the kando side of a job.
type Job struct {
	Config *Config
	// CredentialsPath is a file that can change while the job runs.
	CredentialsPath string
	// Socket and Marker are explained in datasocket.Service.
	Socket string
	Marker string
	// CacheDir is a folder for the files of Kopia.
	CacheDir string
	// Log is where the result goes.
	Log io.Writer

	once sync.Once
}

// store saves and returns one backup.
type store interface {
	// save stores everything from r. If reading fails, no backup may be left.
	save(ctx context.Context, r io.Reader) (*Result, error)
	open(ctx context.Context) (io.ReadCloser, error)
}

// Run does the job. It returns once ctx is canceled or the job can't continue.
// Failures of the transfer itself are only reported as a result, because the
// other container decides when the pod ends.
func (j *Job) Run(ctx context.Context) error {
	service := &datasocket.Service{
		Socket:        j.Socket,
		Marker:        j.Marker,
		ShutdownGrace: shutdownGrace,
	}
	switch j.Config.Operation {
	case OperationBackup:
		service.Save = j.save
	case OperationRestore:
		service.Open = j.open
		service.Sent = j.sent
	case OperationDelete:
		return j.report(j.delete(ctx))
	case OperationBackupVolume:
		return j.report(j.saveVolume(ctx))
	case OperationRestoreVolume:
		return j.report(j.restoreVolume(ctx))
	default:
		return j.report(nil, errkit.New("Unknown operation", "operation", j.Config.Operation))
	}
	return service.Run(ctx)
}

// report writes the result to the log. Only the first call has an effect.
func (j *Job) report(result *Result, err error) error {
	if err != nil {
		result = &Result{Reason: reasonOf(err), Message: j.redact(err.Error())}
		var f *Failure
		if errors.As(err, &f) {
			result.Files = f.Files
		}
	}
	j.once.Do(func() {
		if writeErr := WriteResult(j.Log, result); writeErr != nil {
			err = errors.Join(err, writeErr)
		}
	})
	return err
}

func (j *Job) save(ctx context.Context, r io.Reader) error {
	result, err := j.saveStream(ctx, r)
	return j.report(result, err)
}

func (j *Job) saveStream(ctx context.Context, r io.Reader) (*Result, error) {
	src := &sourceReader{reader: r}
	buffered := bufio.NewReader(src)
	if _, err := buffered.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, &Failure{Reason: ReasonNoData, Err: errkit.New("The stream was empty")}
		}
		return nil, &Failure{Reason: ReasonStreamBroken, Err: err}
	}
	s, err := j.store(ctx)
	if err != nil {
		return nil, &Failure{Reason: ReasonUploadFailed, Err: err}
	}
	result, err := s.save(ctx, buffered)
	if err == nil {
		return result, nil
	}
	if src.err != nil {
		return nil, &Failure{Reason: ReasonStreamBroken, Err: src.err}
	}
	if ctx.Err() != nil {
		// The context ends with the connection.
		return nil, &Failure{Reason: ReasonStreamBroken, Err: err}
	}
	var f *Failure
	if errors.As(err, &f) {
		return nil, err
	}
	return nil, &Failure{Reason: ReasonUploadFailed, Err: err}
}

func (j *Job) open(ctx context.Context) (io.ReadCloser, error) {
	s, err := j.store(ctx)
	if err == nil {
		var r io.ReadCloser
		if r, err = s.open(ctx); err == nil {
			return &sourceReader{reader: r, closer: r}, nil
		}
	}
	var f *Failure
	if !errors.As(err, &f) {
		err = &Failure{Reason: ReasonDownloadFailed, Err: err}
	}
	return nil, j.report(nil, err)
}

func (j *Job) sent(size int64, err error) {
	var srcErr *sourceError
	switch {
	case err == nil:
		_ = j.report(&Result{Path: j.Config.Path, Size: size}, nil)
	case errors.Is(err, datasocket.ErrDisconnected) || !errors.As(err, &srcErr):
		_ = j.report(nil, &Failure{Reason: ReasonStreamBroken, Err: err})
	default:
		_ = j.report(nil, &Failure{Reason: ReasonDownloadFailed, Err: err})
	}
}

// sourceError marks errors from reading, to tell them from errors in writing.
type sourceError struct {
	error
}

func (e *sourceError) Unwrap() error { return e.error }

// sourceReader marks and remembers the error of a reader.
type sourceReader struct {
	reader io.Reader
	closer io.Closer
	err    error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
		return n, &sourceError{err}
	}
	return n, err
}

func (s *sourceReader) Close() error {
	return s.closer.Close()
}

func (j *Job) store(ctx context.Context) (store, error) {
	if j.Config.Kopia != nil {
		return &kopiaStore{job: j}, nil
	}
	streamer, err := j.streamer(ctx)
	if err != nil {
		return nil, err
	}
	return &objectStore{streamer: streamer, config: j.Config}, nil
}

func (j *Job) storageSecret(context.Context) (*objectstore.Secret, error) {
	creds, err := ReadCredentials(j.CredentialsPath)
	if err != nil {
		return nil, err
	}
	return creds.Storage, nil
}

func (j *Job) streamer(ctx context.Context) (objectstore.Streamer, error) {
	pc, err := location.ProviderConfig(j.Config.Location, j.Config.SkipSSLVerify)
	if err != nil {
		return nil, err
	}
	return objectstore.NewStreamer(ctx, pc, j.Config.Location.Bucket, j.storageSecret)
}

// objectStore keeps a backup as a plain object.
type objectStore struct {
	streamer objectstore.Streamer
	config   *Config
}

func (s *objectStore) name() string {
	return location.ObjectName(s.config.Location, s.config.Path)
}

func (s *objectStore) save(ctx context.Context, r io.Reader) (*Result, error) {
	size, err := s.streamer.Upload(ctx, s.name(), r)
	if err != nil {
		return nil, err
	}
	return &Result{Path: s.config.Path, Size: size}, nil
}

func (s *objectStore) open(ctx context.Context) (io.ReadCloser, error) {
	return s.streamer.Open(ctx, s.name())
}

// signedURL matches the signature in the address of an Azure request.
var signedURL = regexp.MustCompile(`(?i)(sig=)[^&"\s]+`)

// redact removes credentials from a message for the log. The messages of the
// storage libraries aren't meant to have any, but this can't be relied on.
func (j *Job) redact(message string) string {
	message = signedURL.ReplaceAllString(message, "${1}[redacted]")
	creds, err := ReadCredentials(j.CredentialsPath)
	if err != nil {
		return message
	}
	values := []string{creds.KopiaPassword}
	if creds.Storage == nil {
		creds.Storage = &objectstore.Secret{}
	}
	if s := creds.Storage.Aws; s != nil {
		values = append(values, s.SecretAccessKey, s.SessionToken)
	}
	if s := creds.Storage.Azure; s != nil {
		values = append(values, s.StorageKey, s.SASToken)
	}
	if s := creds.Storage.Gcp; s != nil {
		values = append(values, s.ServiceKey)
	}
	for _, v := range values {
		if v != "" {
			message = strings.ReplaceAll(message, v, "[redacted]")
		}
	}
	return message
}
