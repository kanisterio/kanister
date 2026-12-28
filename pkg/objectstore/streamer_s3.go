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
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/kanisterio/errkit"
)

const (
	// s3SecretCheckInterval is how often the credentials are read again.
	s3SecretCheckInterval = time.Minute
	// maxDownloadRetries is how many times in a row a download that breaks is
	// continued without receiving any data.
	maxDownloadRetries = 5
)

// s3SecretProvider lets the AWS SDK read credentials from a SecretFunc.
type s3SecretProvider struct {
	secret SecretFunc
}

func (p s3SecretProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	s, err := p.secret(ctx)
	if err != nil {
		return aws.Credentials{}, err
	}
	if s == nil || s.Aws == nil {
		return aws.Credentials{}, errkit.New("AWS Secret required to access S3")
	}
	return aws.Credentials{
		AccessKeyID:     s.Aws.AccessKeyID,
		SecretAccessKey: s.Aws.SecretAccessKey,
		SessionToken:    s.Aws.SessionToken,
		Source:          "KanisterSecret",
		// This isn't when the credentials stop working, but when the SDK asks
		// for them again.
		CanExpire: true,
		Expires:   time.Now().Add(s3SecretCheckInterval),
	}, nil
}

type s3Streamer struct {
	client *s3.Client
	bucket string
	sizeOf func(number int) int
}

// ErrObjectExists is returned by CreateS3Object.
var ErrObjectExists = errors.New("object already exists")

// CreateS3Object stores a small object, but never replaces another one. Stores
// that can't check that when they write are only asked beforehand.
func CreateS3Object(ctx context.Context, config ProviderConfig, bucket string, secret SecretFunc, name string, data []byte) error {
	streamer, err := NewStreamer(ctx, config, bucket, secret)
	if err != nil {
		return err
	}
	s, ok := streamer.(*s3Streamer)
	if !ok {
		return errkit.New(fmt.Sprintf("%s isn't a store of the type %s", config.Type, ProviderTypeS3))
	}
	version, err := s.Version(ctx, name)
	if err != nil {
		return err
	}
	if version != "" {
		return ErrObjectExists
	}
	in := &s3.PutObjectInput{
		Bucket:        aws.String(bucket),
		Key:           aws.String(cloudName(name)),
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))),
		IfNoneMatch:   aws.String("*"),
	}
	_, err = s.client.PutObject(ctx, in)
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "PreconditionFailed", "ConditionalRequestConflict":
			return ErrObjectExists
		case "NotImplemented", "InvalidArgument":
			in.IfNoneMatch, in.Body = nil, bytes.NewReader(data)
			_, err = s.client.PutObject(ctx, in)
		}
	}
	return errkit.Wrap(err, "Failed to create the object", "bucket", bucket, "name", name)
}

func newS3Streamer(ctx context.Context, config ProviderConfig, bucket string, current *Secret, secret SecretFunc) (Streamer, error) {
	if current.Type != SecretTypeAwsAccessKey {
		return nil, errkit.New(fmt.Sprintf("invalid secret type %s", current.Type))
	}
	config, err := s3BucketConfig(ctx, config, current, bucket)
	if err != nil {
		return nil, err
	}
	awsCfg := aws.Config{
		Region:      normalizeBucketLocation(config.Region),
		Credentials: aws.NewCredentialsCache(s3SecretProvider{secret: secret}),
		// S3-compatible stores often reject the checksums that the SDK adds by
		// default.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if config.Endpoint != "" {
			o.BaseEndpoint = aws.String(config.Endpoint)
			o.UsePathStyle = true
		}
		if config.SkipSSLVerify {
			o.HTTPClient = skipSSLVerifyHTTPClient()
		}
	})
	return &s3Streamer{client: client, bucket: bucket, sizeOf: partSize}, nil
}

func (s *s3Streamer) Upload(ctx context.Context, name string, r io.Reader) (int64, error) {
	n, err := uploadParts(ctx, r, &s3PartWriter{s3Streamer: s, name: cloudName(name)}, s.sizeOf)
	return n, errkit.Wrap(err, "Failed to upload the object", "bucket", s.bucket, "name", name)
}

func (s *s3Streamer) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	r := &s3ObjectReader{ctx: ctx, streamer: s, name: cloudName(name)}
	if err := r.open(); err != nil {
		return nil, errkit.Wrap(err, "Failed to open the object", "bucket", s.bucket, "name", name)
	}
	return r, nil
}

func (s *s3Streamer) Remove(ctx context.Context, name string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(cloudName(name)),
	})
	if errors.Is(s3Error(err), ErrObjectNotFound) {
		return nil
	}
	return errkit.Wrap(err, "Failed to delete the object", "bucket", s.bucket, "name", name)
}

func (s *s3Streamer) Version(ctx context.Context, name string) (string, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(cloudName(name)),
	})
	if errors.Is(s3Error(err), ErrObjectNotFound) {
		return "", nil
	}
	if err != nil {
		return "", errkit.Wrap(err, "Failed to look up the object", "bucket", s.bucket, "name", name)
	}
	return fmt.Sprintf("%s %d", aws.ToString(out.ETag), aws.ToTime(out.LastModified).UnixNano()), nil
}

// s3Error replaces the errors for a missing object with ErrObjectNotFound.
func s3Error(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NoSuchKey" || apiErr.ErrorCode() == "NotFound") {
		return ErrObjectNotFound
	}
	return err
}

type s3PartWriter struct {
	*s3Streamer
	name     string
	uploadID *string

	mu    sync.Mutex
	parts []s3types.CompletedPart
}

func (w *s3PartWriter) putWhole(ctx context.Context, data []byte) error {
	_, err := w.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(w.bucket),
		Key:           aws.String(w.name),
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))),
	})
	return err
}

func (w *s3PartWriter) start(ctx context.Context) error {
	out, err := w.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(w.bucket),
		Key:    aws.String(w.name),
	})
	if err != nil {
		return err
	}
	w.uploadID = out.UploadId
	return nil
}

func (w *s3PartWriter) putPart(ctx context.Context, number int, data []byte) error {
	partNumber := aws.Int32(int32(number)) //nolint:gosec // partSize keeps the number of parts small.
	out, err := w.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        aws.String(w.bucket),
		Key:           aws.String(w.name),
		UploadId:      w.uploadID,
		PartNumber:    partNumber,
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))),
	})
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.parts = append(w.parts, s3types.CompletedPart{ETag: out.ETag, PartNumber: partNumber})
	return nil
}

func (w *s3PartWriter) complete(ctx context.Context, _ int) error {
	sort.Slice(w.parts, func(i, j int) bool {
		return *w.parts[i].PartNumber < *w.parts[j].PartNumber
	})
	_, err := w.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(w.bucket),
		Key:             aws.String(w.name),
		UploadId:        w.uploadID,
		MultipartUpload: &s3types.CompletedMultipartUpload{Parts: w.parts},
	})
	return err
}

func (w *s3PartWriter) abort(ctx context.Context) error {
	_, err := w.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(w.bucket),
		Key:      aws.String(w.name),
		UploadId: w.uploadID,
	})
	return err
}

// s3ObjectReader reads an object, and continues where it was if the connection
// breaks. Restoring a large backup can take hours, and the store may close a
// connection that long.
type s3ObjectReader struct {
	ctx      context.Context
	streamer *s3Streamer
	name     string

	body    io.ReadCloser
	etag    *string
	size    int64
	offset  int64
	retries int
}

func (r *s3ObjectReader) open() error {
	in := &s3.GetObjectInput{
		Bucket: aws.String(r.streamer.bucket),
		Key:    aws.String(r.name),
	}
	if r.etag != nil {
		// Fail rather than continue with a different object.
		in.IfMatch = r.etag
		in.Range = aws.String(fmt.Sprintf("bytes=%d-", r.offset))
	}
	out, err := r.streamer.client.GetObject(r.ctx, in, func(o *s3.Options) {
		o.RetryMaxAttempts = maxDownloadRetries
	})
	if err != nil {
		return s3Error(err)
	}
	if r.etag == nil {
		r.etag = out.ETag
		r.size = aws.ToInt64(out.ContentLength)
	}
	r.body = out.Body
	return nil
}

func (r *s3ObjectReader) Read(p []byte) (int, error) {
	for {
		n, err := r.body.Read(p)
		r.offset += int64(n)
		if n > 0 {
			r.retries = 0
			return n, nil
		}
		if err == nil || r.offset >= r.size {
			return 0, err
		}
		// The connection ended before the object did.
		if r.ctx.Err() != nil {
			return 0, r.ctx.Err()
		}
		if r.retries++; r.retries > maxDownloadRetries || r.etag == nil {
			return 0, errkit.Wrap(noEOF(err), "Download was cut off", "name", r.name)
		}
		_ = r.body.Close()
		r.body = http.NoBody
		if err := r.open(); err != nil {
			return 0, errkit.Wrap(err, "Failed to continue the download", "name", r.name)
		}
	}
}

func (r *s3ObjectReader) Close() error {
	return r.body.Close()
}

// noEOF makes sure that a download that was cut off can't look finished.
func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
