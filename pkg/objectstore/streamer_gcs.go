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

package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"

	"cloud.google.com/go/storage"
	"github.com/kanisterio/errkit"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
)

// gcsChunkSize is how much of an upload is held in memory, so that a chunk can be
// sent again.
const gcsChunkSize = 16 << 20

type gcsStreamer struct {
	bucket *storage.BucketHandle
	name   string
}

func newGCSStreamer(ctx context.Context, bucket string, secret *Secret) (Streamer, error) {
	if secret.Type != SecretTypeGcpServiceAccountKey || secret.Gcp == nil {
		return nil, errkit.New(fmt.Sprintf("invalid secret type %s", secret.Type))
	}
	jwt, err := google.JWTConfigFromJSON([]byte(secret.Gcp.ServiceKey), storage.ScopeReadWrite)
	if err != nil {
		return nil, errkit.Wrap(err, "Invalid Google service account key")
	}
	// The token source refreshes tokens for as long as the client is used, so
	// it mustn't stop when ctx does.
	return newGCSStreamerWithOptions(ctx, bucket, option.WithTokenSource(jwt.TokenSource(context.WithoutCancel(ctx))))
}

func newGCSStreamerWithOptions(ctx context.Context, bucket string, opts ...option.ClientOption) (Streamer, error) {
	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, errkit.Wrap(err, "Failed to create the Google Cloud Storage client")
	}
	return &gcsStreamer{bucket: client.Bucket(bucket), name: bucket}, nil
}

func (s *gcsStreamer) Upload(ctx context.Context, name string, r io.Reader) (int64, error) {
	// Canceling the context is the only way to stop a writer without creating
	// the object.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := s.bucket.Object(cloudName(name)).NewWriter(ctx)
	w.ChunkSize = gcsChunkSize
	n, err := io.Copy(w, r)
	if err != nil {
		cancel()
		_ = w.Close()
		return 0, errkit.Wrap(err, "Failed to upload the object", "bucket", s.name, "name", name)
	}
	if err := w.Close(); err != nil {
		return 0, errkit.Wrap(err, "Failed to upload the object", "bucket", s.name, "name", name)
	}
	return n, nil
}

func (s *gcsStreamer) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	r, err := s.bucket.Object(cloudName(name)).ReadCompressed(true).NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			err = ErrObjectNotFound
		}
		return nil, errkit.Wrap(err, "Failed to open the object", "bucket", s.name, "name", name)
	}
	return r, nil
}

func (s *gcsStreamer) Remove(ctx context.Context, name string) error {
	err := s.bucket.Object(cloudName(name)).Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	return errkit.Wrap(err, "Failed to delete the object", "bucket", s.name, "name", name)
}

func (s *gcsStreamer) Version(ctx context.Context, name string) (string, error) {
	attrs, err := s.bucket.Object(cloudName(name)).Attrs(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return "", nil
	}
	if err != nil {
		return "", errkit.Wrap(err, "Failed to look up the object", "bucket", s.name, "name", name)
	}
	return strconv.FormatInt(attrs.Generation, 10), nil
}
