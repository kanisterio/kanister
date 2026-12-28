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
	"crypto/md5" //nolint:gosec
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/check.v1"
)

const fakeS3Bucket = "bucket"

// fakeS3 implements the S3 calls that are needed to open a bucket and upload to
// it. It keeps checksums instead of data, to be able to receive large objects.
type fakeS3 struct {
	mu          sync.Mutex
	parts       map[string]string // part number -> checksum
	received    int64
	creates     int
	puts        int
	completed   int
	aborted     int
	badMD5      int
	paths       map[string]bool
	header      http.Header   // of the PutObject or CreateMultipartUpload request
	partStarted chan struct{} // if set, signals each part and blocks it until the client goes away
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodHead:
	case r.Method == http.MethodGet && q.Has("location"):
		_, _ = fmt.Fprint(w, `<LocationConstraint>eu-west-1</LocationConstraint>`)
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.record(r, func() {
			f.creates++
			f.header = r.Header
		})
		_, _ = fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>id</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == http.MethodPut:
		if f.partStarted != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			f.partStarted <- struct{}{}
			<-r.Context().Done()
			return
		}
		h := md5.New() //nolint:gosec
		n, _ := io.Copy(h, r.Body)
		sum := md5Sum(h)
		f.record(r, func() {
			f.received += n
			if r.Header.Get("Content-Md5") != sum {
				f.badMD5++
			}
			f.parts[q.Get("partNumber")] = sum
			if !q.Has("partNumber") {
				f.puts++
				f.header = r.Header
			}
		})
		w.Header().Set("ETag", `"etag"`)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		f.record(r, func() { f.completed++ })
		_, _ = fmt.Fprint(w, `<CompleteMultipartUploadResult><ETag>"etag"</ETag></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.record(r, func() { f.aborted++ })
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (f *fakeS3) record(r *http.Request, update func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths[r.URL.Path] = true
	update()
}

func md5Sum(h hash.Hash) string {
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

type S3UploadSuite struct {
	s3     *fakeS3
	server *httptest.Server
	bucket Bucket
}

var _ = check.Suite(&S3UploadSuite{})

func (s *S3UploadSuite) SetUpTest(c *check.C) {
	s.s3 = &fakeS3{parts: map[string]string{}, paths: map[string]bool{}}
	// The certificate isn't trusted, so this also covers SkipSSLVerify.
	s.server = httptest.NewTLSServer(s.s3)
	p, err := NewProvider(
		context.Background(),
		ProviderConfig{Type: ProviderTypeS3, Endpoint: s.server.URL, SkipSSLVerify: true},
		&Secret{
			Type: SecretTypeAwsAccessKey,
			Aws:  &SecretAws{AccessKeyID: "key", SecretAccessKey: "secret", SessionToken: "token"},
		},
	)
	c.Assert(err, check.IsNil)
	s.bucket, err = p.GetBucket(context.Background(), fakeS3Bucket)
	c.Assert(err, check.IsNil)
}

func (s *S3UploadSuite) TearDownTest(c *check.C) {
	s.server.Close()
}

// checkRequests verifies the settings that S3-compatible stores depend on.
func (s *S3UploadSuite) checkRequests(c *check.C) {
	// Path-style requests
	c.Check(s.s3.paths, check.DeepEquals, map[string]bool{"/" + fakeS3Bucket + "/dir/obj": true})
	// Buckets with object lock require a checksum
	c.Check(s.s3.badMD5, check.Equals, 0)
	c.Check(s.s3.header.Get("X-Amz-Security-Token"), check.Equals, "token")
	c.Check(s.s3.header.Get("Authorization"), check.Matches, `.*Credential=key/\d+/eu-west-1/s3/.*`)
	c.Check(s.s3.header.Get("X-Amz-Meta-A-B"), check.Equals, "a/b")
	// Not supported by all stores
	for name := range s.s3.header {
		c.Check(strings.HasPrefix(name, "X-Amz-Checksum"), check.Equals, false, check.Commentf(name))
		c.Check(strings.HasPrefix(name, "X-Amz-Sdk-Checksum"), check.Equals, false, check.Commentf(name))
	}
}

// TestPutPipe uploads from an OS pipe, which is what `kando location push -`
// gets as stdin. It has a Seek method that always fails.
func (s *S3UploadSuite) TestPutPipe(c *check.C) {
	pr, pw, err := os.Pipe()
	c.Assert(err, check.IsNil)
	defer pr.Close() //nolint:errcheck

	// Two full parts and a short one
	const lastPart = 1000
	chunk := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	go func() {
		defer pw.Close() //nolint:errcheck
		for n := 0; n < 2*s3UploadPartSize; n += len(chunk) {
			_, _ = pw.Write(chunk)
		}
		_, _ = pw.Write(chunk[:lastPart])
	}()

	err = s.bucket.Put(context.Background(), "/dir/obj", pr, 0, map[string]string{"a/b": "a/b"})
	c.Assert(err, check.IsNil)

	full, last := md5.New(), md5.New() //nolint:gosec
	for n := 0; n < s3UploadPartSize; n += len(chunk) {
		_, _ = full.Write(chunk)
	}
	_, _ = last.Write(chunk[:lastPart])
	c.Check(s.s3.parts, check.DeepEquals, map[string]string{"1": md5Sum(full), "2": md5Sum(full), "3": md5Sum(last)})
	c.Check(s.s3.received, check.Equals, int64(2*s3UploadPartSize+lastPart))
	c.Check(s.s3.creates, check.Equals, 1)
	c.Check(s.s3.completed, check.Equals, 1)
	c.Check(s.s3.puts, check.Equals, 0)
	c.Check(s.s3.aborted, check.Equals, 0)
	s.checkRequests(c)
}

// TestPutSmall verifies that small objects don't use a multipart upload, and
// that only the unread data is uploaded.
func (s *S3UploadSuite) TestPutSmall(c *check.C) {
	partlyRead := bytes.NewReader([]byte("skipped data"))
	_, err := partlyRead.Seek(int64(len("skipped ")), io.SeekStart)
	c.Assert(err, check.IsNil)

	for _, tc := range []struct {
		body io.Reader
		data string
	}{
		{body: bytes.NewReader([]byte("data")), data: "data"},
		{body: bytes.NewReader(nil), data: ""},
		{body: io.MultiReader(strings.NewReader("da"), strings.NewReader("ta")), data: "data"},
		{body: io.MultiReader(), data: ""},
		{body: partlyRead, data: "data"},
	} {
		s.s3.puts = 0
		err := s.bucket.Put(context.Background(), "/dir/obj", tc.body, 0, map[string]string{"a/b": "a/b"})
		c.Assert(err, check.IsNil)
		h := md5.New() //nolint:gosec
		_, _ = h.Write([]byte(tc.data))
		c.Check(s.s3.parts, check.DeepEquals, map[string]string{"": md5Sum(h)})
		c.Check(s.s3.puts, check.Equals, 1)
		c.Check(s.s3.creates, check.Equals, 0)
		s.checkRequests(c)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// TestPutReadError verifies that a stream that fails part way doesn't leave an
// object or parts behind.
func (s *S3UploadSuite) TestPutReadError(c *check.C) {
	body := io.MultiReader(io.LimitReader(zeroReader{}, s3UploadPartSize+1), errReader{errors.New("broken stream")})
	err := s.bucket.Put(context.Background(), "/dir/obj", body, 0, nil)
	c.Assert(err, check.ErrorMatches, `(?s).*failed to upload object to S3.*`)
	c.Check(s.s3.creates, check.Equals, 1)
	c.Check(s.s3.completed, check.Equals, 0)
	c.Check(s.s3.aborted, check.Equals, 1)
}

// TestPutCanceled verifies that the parts are removed when the context is
// canceled during the upload.
func (s *S3UploadSuite) TestPutCanceled(c *check.C) {
	s.s3.partStarted = make(chan struct{}, s3UploadConcurrency)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- s.bucket.Put(ctx, "/dir/obj", io.LimitReader(zeroReader{}, 2*s3UploadPartSize), 0, nil)
	}()
	<-s.s3.partStarted
	cancel()
	select {
	case err := <-done:
		c.Assert(err, check.NotNil)
	case <-time.After(time.Minute):
		c.Fatal("upload didn't stop after its context was canceled")
	}
	c.Check(s.s3.completed, check.Equals, 0)
	c.Check(s.s3.aborted, check.Equals, 1)
}
