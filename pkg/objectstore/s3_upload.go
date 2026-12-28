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
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"time"

	awsv1 "github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
	"github.com/graymeta/stow"
	"github.com/kanisterio/errkit"
)

const (
	// s3UploadPartSize is the size of each part of a multipart upload. The
	// length of a stream isn't known up front and S3 accepts at most 10,000
	// parts, so this limits a streamed object to 625 GiB.
	s3UploadPartSize = 64 * 1024 * 1024

	// s3UploadConcurrency is the number of parts sent in parallel. The uploader
	// buffers at most s3UploadConcurrency+1 parts of a stream, i.e. 192 MiB.
	s3UploadConcurrency = 2

	// s3AbortTimeout bounds the cleanup of a failed multipart upload.
	s3AbortTimeout = time.Minute
)

// newS3Uploader returns an uploader for the bucket that c refers to.
//
// stow's S3 container reads the whole object into memory before it uploads it,
// so uploads don't go through stow. The client is set up the way stow sets up
// its own, with the same SDK, so that uploads reach the same stores as the other
// bucket operations. In particular, SDK v2 differs in its default checksums and
// signed headers, which some S3-compatible stores reject.
func newS3Uploader(cfg ProviderConfig, secret *Secret, c stow.Container) (*s3manager.Uploader, error) {
	if secret == nil || secret.Aws == nil {
		return nil, errkit.New("AWS Secret required to upload to S3")
	}

	httpClient := &http.Client{}
	if cfg.SkipSSLVerify {
		httpClient.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		}
	}

	awsCfg := awsv1.NewConfig().
		WithHTTPClient(httpClient).
		WithRegion(s3ContainerRegion(cfg, c)).
		WithCredentials(credentials.NewStaticCredentials(
			secret.Aws.AccessKeyID,
			secret.Aws.SecretAccessKey,
			secret.Aws.SessionToken,
		))
	if cfg.Endpoint != "" {
		awsCfg = awsCfg.WithEndpoint(cfg.Endpoint).WithS3ForcePathStyle(true)
	}

	sess, err := session.NewSession(awsCfg)
	if err != nil {
		return nil, errkit.Wrap(err, "failed to create S3 session")
	}
	return s3manager.NewUploader(sess, func(u *s3manager.Uploader) {
		u.PartSize = s3UploadPartSize
		u.Concurrency = s3UploadConcurrency
	}), nil
}

// s3ContainerRegion returns the region that stow detected for the bucket, which
// can differ from the one in the config.
func s3ContainerRegion(cfg ProviderConfig, c stow.Container) string {
	if r, ok := c.(interface{ Region() string }); ok && r.Region() != "" {
		return r.Region()
	}
	return normalizeBucketLocation(cfg.Region)
}

// s3Upload stores the data from r in the named object. Data that doesn't fit in
// one part is sent as a multipart upload while it is being read.
func s3Upload(ctx context.Context, u *s3manager.Uploader, bucketName, name string, r io.Reader, tags map[string]string) error {
	_, err := u.UploadWithContext(ctx, &s3manager.UploadInput{
		Bucket:   awsv1.String(bucketName),
		Key:      awsv1.String(name),
		Body:     s3UploadBody(r),
		Metadata: awsv1.StringMap(tags),
	}, s3manager.WithUploaderRequestOptions(abortAfterCancel))
	return errkit.Wrap(err, "failed to upload object to S3")
}

// s3UploadBody hides everything but Read from the uploader. The uploader seeks
// in any body that has a Seek method, which fails for an *os.File that is a
// pipe, e.g. stdin, and ignores the current offset of a regular file.
// Data that is already in memory is passed as is to avoid another copy.
func s3UploadBody(r io.Reader) io.Reader {
	if b, ok := r.(*bytes.Reader); ok && int64(b.Len()) == b.Size() {
		return b
	}
	return struct{ io.Reader }{r}
}

// abortAfterCancel lets the uploader remove the parts of a failed upload even if
// the upload failed because its context was canceled. Parts that are left behind
// aren't visible in the bucket, but they are billed.
func abortAfterCancel(r *request.Request) {
	if r.Operation.Name != "AbortMultipartUpload" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s3AbortTimeout)
	r.SetContext(ctx)
	r.Handlers.Complete.PushBack(func(*request.Request) { cancel() })
}
