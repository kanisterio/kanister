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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing/iotest"
	"time"

	"google.golang.org/api/option"
	"gopkg.in/check.v1"

	"github.com/kanisterio/kanister/pkg/testutil/fakes3"
)

const streamBucket = "backups"

var errSource = errors.New("the source broke")

type StreamerSuite struct{}

var _ = check.Suite(&StreamerSuite{})

func awsSecret() *Secret {
	return &Secret{
		Type: SecretTypeAwsAccessKey,
		Aws:  &SecretAws{AccessKeyID: fakes3.AccessKeyID, SecretAccessKey: fakes3.SecretAccessKey},
	}
}

// smallParts makes multipart uploads testable without large objects.
func smallParts(number int) int {
	if number > 3 {
		return 20
	}
	return 10
}

func newTestS3Streamer(c *check.C, srv *fakes3.Server) *s3Streamer {
	st, err := NewStreamer(context.Background(), ProviderConfig{Type: ProviderTypeS3, Endpoint: srv.URL, Region: "us-east-1"}, streamBucket, StaticSecret(awsSecret()))
	c.Assert(err, check.IsNil)
	s := st.(*s3Streamer)
	s.sizeOf = smallParts
	return s
}

func readObject(c *check.C, s Streamer, name string) string {
	r, err := s.Open(context.Background(), name)
	c.Assert(err, check.IsNil)
	defer r.Close() //nolint:errcheck
	data, err := io.ReadAll(r)
	c.Assert(err, check.IsNil)
	return string(data)
}

// brokenReader returns some data and then an error.
func brokenReader(data string, err error) io.Reader {
	return io.MultiReader(strings.NewReader(data), iotest.ErrReader(err))
}

// contentOf returns n bytes that differ from each other, so that parts in the
// wrong order are noticed.
func contentOf(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%d,", i)
	}
	return b.String()[:n]
}

func (s *StreamerSuite) TestPartSizesFitTheLargestObject(c *check.C) {
	c.Assert(partSize(1), check.Equals, 8<<20)
	c.Assert(partSize(1000), check.Equals, 8<<20)
	c.Assert(partSize(1001), check.Equals, 16<<20)
	c.Assert(partSize(10000), check.Equals, 2048<<20)
	total, parts := int64(0), 0
	for total < 5<<40 {
		parts++
		total += int64(partSize(parts))
	}
	c.Assert(parts <= 10000, check.Equals, true, check.Commentf("%d parts", parts))
}

func (s *StreamerSuite) TestS3RoundTrip(c *check.C) {
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	st := newTestS3Streamer(c, srv)
	ctx := context.Background()
	for _, size := range []int{0, 1, 9, 10, 11, 20, 30, 31, 50, 51, 1000} {
		want := contentOf(size)
		// One byte at a time, as a slow command could write.
		n, err := st.Upload(ctx, "/a/dump", iotest.OneByteReader(strings.NewReader(want)))
		c.Assert(err, check.IsNil)
		c.Assert(n, check.Equals, int64(size))
		c.Assert(readObject(c, st, "a/dump"), check.Equals, want)
	}
	c.Assert(srv.Keys(streamBucket), check.DeepEquals, []string{"a/dump"})
	c.Assert(srv.OpenUploads(), check.Equals, 0)
}

func (s *StreamerSuite) TestS3BrokenSourceLeavesNothing(c *check.C) {
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	st := newTestS3Streamer(c, srv)
	// io.ErrUnexpectedEOF is what a cut-off HTTP request returns.
	for _, cause := range []error{errSource, io.ErrUnexpectedEOF} {
		for _, size := range []int{0, 5, 10, 95} {
			_, err := st.Upload(context.Background(), "dump", brokenReader(contentOf(size), cause))
			c.Assert(errors.Is(err, cause), check.Equals, true, check.Commentf("size %d: %v", size, err))
		}
	}
	c.Assert(srv.Keys(streamBucket), check.HasLen, 0)
	c.Assert(srv.OpenUploads(), check.Equals, 0)
	c.Assert(srv.AbortedUploads() > 0, check.Equals, true)
}

func (s *StreamerSuite) TestS3FailedRequests(c *check.C) {
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	st := newTestS3Streamer(c, srv)
	var reject func(r *http.Request) bool
	srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !reject(r) {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body)
		fakes3.Fail(w, http.StatusForbidden, "AccessDenied")
		return true
	}
	for _, tc := range []struct {
		name   string
		size   int
		reject func(r *http.Request) bool
	}{
		{"whole", 5, func(r *http.Request) bool { return r.Method == http.MethodPut }},
		{"start", 95, func(r *http.Request) bool { return r.URL.Query().Has("uploads") }},
		{"part", 95, func(r *http.Request) bool { return r.URL.Query().Get("partNumber") == "3" }},
		{"complete", 95, func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Query().Has("uploadId") }},
	} {
		reject = tc.reject
		_, err := st.Upload(context.Background(), "dump", strings.NewReader(contentOf(tc.size)))
		c.Assert(err, check.ErrorMatches, "(?s).*AccessDenied.*", check.Commentf(tc.name))
		c.Assert(srv.OpenUploads(), check.Equals, 0)
	}
	// The failure to clean up is reported too.
	reject = func(r *http.Request) bool { return r.Method == http.MethodDelete }
	_, err := st.Upload(context.Background(), "dump", brokenReader(contentOf(95), errSource))
	c.Assert(errors.Is(err, errSource), check.Equals, true)
	c.Assert(srv.OpenUploads(), check.Equals, 1)
	c.Assert(st.Remove(context.Background(), "dump"), check.ErrorMatches, "(?s).*AccessDenied.*")
	c.Assert(srv.Keys(streamBucket), check.HasLen, 0)
}

func (s *StreamerSuite) TestS3CanceledUploadIsRemoved(c *check.C) {
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	st := newTestS3Streamer(c, srv)
	ctx, cancel := context.WithCancel(context.Background())
	src := io.MultiReader(strings.NewReader(contentOf(95)), readerFunc(func([]byte) (int, error) {
		cancel()
		return 0, io.EOF
	}))
	_, err := st.Upload(ctx, "dump", src)
	c.Assert(errors.Is(err, context.Canceled), check.Equals, true)
	c.Assert(srv.Keys(streamBucket), check.HasLen, 0)
	c.Assert(srv.OpenUploads(), check.Equals, 0)
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func (s *StreamerSuite) TestS3RemoveDeletesOnlyOneObject(c *check.C) {
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	st := newTestS3Streamer(c, srv)
	srv.Put(streamBucket, "dump", nil)
	srv.Put(streamBucket, "dump-2", nil)
	c.Assert(st.Remove(context.Background(), "dump"), check.IsNil)
	c.Assert(srv.Keys(streamBucket), check.DeepEquals, []string{"dump-2"})
	c.Assert(st.Remove(context.Background(), "dump"), check.IsNil)
	_, err := st.Open(context.Background(), "dump")
	c.Assert(errors.Is(err, ErrObjectNotFound), check.Equals, true)
}

// cutOff answers a GET with the right headers but only part of the content.
func (s *StreamerSuite) TestS3Version(c *check.C) {
	ctx := context.Background()
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	st := newTestS3Streamer(c, srv)
	none, err := st.Version(ctx, "dump")
	c.Assert(err, check.IsNil)
	c.Assert(none, check.Equals, "")
	srv.Put(streamBucket, "dump", []byte("a"))
	first, err := st.Version(ctx, "dump")
	c.Assert(err, check.IsNil)
	srv.Put(streamBucket, "dump", []byte("b"))
	second, err := st.Version(ctx, "dump")
	c.Assert(err, check.IsNil)
	c.Assert(first == second, check.Equals, false)
	srv.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	_, err = st.Version(ctx, "dump")
	c.Assert(err, check.NotNil)
}

func (s *StreamerSuite) TestCreateS3Object(c *check.C) {
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	config := ProviderConfig{Type: ProviderTypeS3, Endpoint: srv.URL, Region: "us-east-1"}
	create := func(name, data string) error {
		return CreateS3Object(context.Background(), config, streamBucket, StaticSecret(awsSecret()), name, []byte(data))
	}
	c.Assert(create("/a", "1"), check.IsNil)
	c.Assert(create("a", "2"), check.Equals, ErrObjectExists)
	data, _ := srv.Object(streamBucket, "a")
	c.Assert(string(data), check.Equals, "1")

	// Somebody else creates the object after it was looked for.
	srv.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut {
			srv.Put(streamBucket, "b", []byte("other"))
		}
		return false
	}
	c.Assert(create("b", "1"), check.Equals, ErrObjectExists)
	data, _ = srv.Object(streamBucket, "b")
	c.Assert(string(data), check.Equals, "other")

	fail := func(method string, status int, code string) {
		srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != method || (method == http.MethodPut && r.Header.Get("If-None-Match") == "") {
				return false
			}
			fakes3.Fail(w, status, code)
			return true
		}
	}
	// Some stores don't know conditions.
	for i, code := range []string{"NotImplemented", "InvalidArgument"} {
		fail(http.MethodPut, http.StatusBadRequest, code)
		name := fmt.Sprintf("c%d", i)
		c.Assert(create(name, "1"), check.IsNil)
		data, _ = srv.Object(streamBucket, name)
		c.Assert(string(data), check.Equals, "1")
	}
	fail(http.MethodPut, http.StatusForbidden, "AccessDenied")
	c.Assert(create("d", "1"), check.ErrorMatches, "Failed to create the object.*")
	fail(http.MethodHead, http.StatusForbidden, "AccessDenied")
	c.Assert(create("d", "1"), check.NotNil)

	config.Type = ProviderTypeGCS
	c.Assert(create("d", "1"), check.NotNil)
	gcs := StaticSecret(&Secret{Type: SecretTypeGcpServiceAccountKey, Gcp: &SecretGcp{ServiceKey: serviceAccountKey(c)}})
	c.Assert(CreateS3Object(context.Background(), config, streamBucket, gcs, "d", nil), check.ErrorMatches, ".*isn't a store of the type S3.*")
}

func cutOff(w http.ResponseWriter, r *http.Request, data string, n int) {
	from := 0
	if rng := r.Header.Get("Range"); rng != "" {
		_, _ = fmt.Sscanf(rng, "bytes=%d-", &from)
	}
	w.Header().Set("ETag", `"v1"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)-from))
	_, _ = io.WriteString(w, data[from:min(from+n, len(data))])
	w.(http.Flusher).Flush()
	panic(http.ErrAbortHandler)
}

func (s *StreamerSuite) TestS3DownloadContinues(c *check.C) {
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	st := newTestS3Streamer(c, srv)
	want := contentOf(100)
	perRequest := int64(30)
	var matched atomic.Int64
	srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		if r.Header.Get("If-Match") == `"v1"` {
			matched.Add(1)
		}
		cutOff(w, r, want, int(atomic.LoadInt64(&perRequest)))
		return true
	}
	c.Assert(readObject(c, st, "dump"), check.Equals, want)
	c.Assert(matched.Load() >= 3, check.Equals, true)

	// Without any progress the download fails, instead of looking finished.
	atomic.StoreInt64(&perRequest, 0)
	r, err := st.Open(context.Background(), "dump")
	c.Assert(err, check.IsNil)
	defer r.Close() //nolint:errcheck
	_, err = io.ReadAll(r)
	c.Assert(err, check.ErrorMatches, "(?s).*cut off.*")
}

func (s *StreamerSuite) TestS3DownloadFailsIfObjectChanges(c *check.C) {
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	st := newTestS3Streamer(c, srv)
	srv.Put(streamBucket, "dump", []byte("a different backup"))
	first := true
	srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !first {
			return false
		}
		first = false
		cutOff(w, r, contentOf(100), 30)
		return true
	}
	r, err := st.Open(context.Background(), "dump")
	c.Assert(err, check.IsNil)
	_, err = io.ReadAll(r)
	c.Assert(err, check.ErrorMatches, "(?s).*Failed to continue.*")
	c.Assert(r.Close(), check.IsNil)
}

func (s *StreamerSuite) TestS3DownloadStopsWhenCanceled(c *check.C) {
	srv := fakes3.New(streamBucket)
	defer srv.Close()
	st := newTestS3Streamer(c, srv)
	srv.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet {
			cutOff(w, r, contentOf(100), 30)
		}
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	r, err := st.Open(ctx, "dump")
	c.Assert(err, check.IsNil)
	defer r.Close() //nolint:errcheck
	cancel()
	_, err = io.ReadAll(r)
	c.Assert(errors.Is(err, context.Canceled), check.Equals, true)
}

func (s *StreamerSuite) TestS3UsesNewCredentials(c *check.C) {
	secret := awsSecret()
	p := s3SecretProvider{secret: func(context.Context) (*Secret, error) { return secret, nil }}
	creds, err := p.Retrieve(context.Background())
	c.Assert(err, check.IsNil)
	c.Assert(creds.CanExpire, check.Equals, true)
	c.Assert(time.Until(creds.Expires) <= s3SecretCheckInterval, check.Equals, true)
	secret.Aws.SessionToken = "renewed"
	creds, err = p.Retrieve(context.Background())
	c.Assert(err, check.IsNil)
	c.Assert(creds.SessionToken, check.Equals, "renewed")
	secret = nil
	_, err = p.Retrieve(context.Background())
	c.Assert(err, check.NotNil)
	p.secret = func(context.Context) (*Secret, error) { return nil, errSource }
	_, err = p.Retrieve(context.Background())
	c.Assert(err, check.Equals, errSource)
}

func (s *StreamerSuite) TestNewStreamerRejectsWrongSecrets(c *check.C) {
	ctx := context.Background()
	for _, tc := range []struct {
		typ    ProviderType
		secret SecretFunc
	}{
		{ProviderTypeS3, StaticSecret(nil)},
		{ProviderTypeS3, func(context.Context) (*Secret, error) { return nil, errSource }},
		{ProviderTypeS3, StaticSecret(&Secret{Type: SecretTypeAzStorageAccount})},
		{ProviderTypeS3, StaticSecret(&Secret{Type: SecretTypeAwsAccessKey})},
		{ProviderTypeGCS, StaticSecret(&Secret{Type: SecretTypeAwsAccessKey})},
		{ProviderTypeGCS, StaticSecret(&Secret{Type: SecretTypeGcpServiceAccountKey, Gcp: &SecretGcp{ServiceKey: "no key"}})},
		{ProviderTypeAzure, StaticSecret(&Secret{Type: SecretTypeAwsAccessKey})},
		{ProviderTypeAzure, StaticSecret(&Secret{Type: SecretTypeAzStorageAccount, Azure: &SecretAzure{StorageAccount: "a", StorageKey: "not base64!"}})},
		{ProviderTypeAzure, StaticSecret(&Secret{Type: SecretTypeAzStorageAccount, Azure: &SecretAzure{StorageAccount: "a", EnvironmentName: "Mars"}})},
		{"FTP", StaticSecret(&Secret{})},
	} {
		_, err := NewStreamer(ctx, ProviderConfig{Type: tc.typ, Endpoint: "http://127.0.0.1:1"}, streamBucket, tc.secret)
		c.Check(err, check.NotNil, check.Commentf("%s", tc.typ))
	}
	for _, sec := range []*Secret{
		{Type: SecretTypeAzStorageAccount, Azure: &SecretAzure{StorageAccount: "acct", StorageKey: "a2V5"}},
		{Type: SecretTypeAzStorageAccount, Azure: &SecretAzure{StorageAccount: "acct", SASToken: "sig=x", EnvironmentName: "AzureUSGovernmentCloud"}},
	} {
		_, err := NewStreamer(ctx, ProviderConfig{Type: ProviderTypeAzure}, streamBucket, StaticSecret(sec))
		c.Check(err, check.IsNil)
	}
	_, err := NewStreamer(ctx, ProviderConfig{Type: ProviderTypeGCS}, streamBucket, StaticSecret(&Secret{
		Type: SecretTypeGcpServiceAccountKey,
		Gcp:  &SecretGcp{ServiceKey: serviceAccountKey(c)},
	}))
	c.Check(err, check.IsNil)
	_, err = NewStreamer(ctx, ProviderConfig{Type: ProviderTypeS3, Endpoint: "https://127.0.0.1:1", SkipSSLVerify: true}, streamBucket, StaticSecret(awsSecret()))
	c.Check(err, check.IsNil)
}

func serviceAccountKey(c *check.C) string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	c.Assert(err, check.IsNil)
	data, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "kanister@example.iam.gserviceaccount.com",
		"token_uri":    "http://127.0.0.1:1/token",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
	})
	c.Assert(err, check.IsNil)
	return string(data)
}

func (s *StreamerSuite) TestAzureEndpoint(c *check.C) {
	e, err := AzureBlobEndpoint(&SecretAzure{StorageAccount: "acct"})
	c.Assert(err, check.IsNil)
	c.Assert(e, check.Equals, "https://acct.blob.core.windows.net")
	e, err = AzureBlobEndpoint(&SecretAzure{StorageAccount: "acct", EnvironmentName: "AzureUSGovernmentCloud"})
	c.Assert(err, check.IsNil)
	c.Assert(e, check.Equals, "https://acct.blob.core.usgovcloudapi.net")
}

// fakeAzure implements the blob requests that azureStreamer makes.
type fakeAzure struct {
	mu     sync.Mutex
	blobs  map[string]string
	blocks map[string]string
	fail   bool
	noETag bool
}

func (f *fakeAzure) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	name := r.URL.Path
	switch comp := r.URL.Query().Get("comp"); {
	case f.fail:
		w.Header().Set("X-Ms-Error-Code", "AuthorizationFailure")
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodPut && comp == "block":
		f.blocks[r.URL.Query().Get("blockid")] = string(body)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut && comp == "blocklist":
		var list struct{ Latest []string }
		_ = xml.Unmarshal(body, &list)
		var data string
		for _, id := range list.Latest {
			data += f.blocks[id]
		}
		f.blobs[name] = data
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut:
		f.blobs[name] = string(body)
		w.WriteHeader(http.StatusCreated)
	default:
		data, ok := f.blobs[name]
		if !ok {
			w.Header().Set("X-Ms-Error-Code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodDelete {
			delete(f.blobs, name)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if !f.noETag {
			w.Header().Set("ETag", strconv.Itoa(len(data)))
		}
		_, _ = io.WriteString(w, data)
	}
}

func (s *StreamerSuite) TestAzure(c *check.C) {
	ctx := context.Background()
	f := &fakeAzure{blobs: map[string]string{}, blocks: map[string]string{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	for _, sec := range []*SecretAzure{
		{StorageAccount: "acct", StorageKey: base64.StdEncoding.EncodeToString([]byte("key"))},
		{StorageAccount: "acct", SASToken: "?sig=x"},
	} {
		f.fail = false
		st, err := newAzureStreamerForEndpoint(srv.URL, streamBucket, sec, nil)
		c.Assert(err, check.IsNil)
		st.(*azureStreamer).sizeOf = smallParts
		for _, size := range []int{0, 9, 10, 11, 300} {
			want := contentOf(size)
			n, err := st.Upload(ctx, "a b/dump", iotest.OneByteReader(strings.NewReader(want)))
			c.Assert(err, check.IsNil)
			c.Assert(n, check.Equals, int64(size))
			c.Assert(readObject(c, st, "a b/dump"), check.Equals, want)
		}
		version, err := st.Version(ctx, "a b/dump")
		c.Assert(err, check.IsNil)
		c.Assert(version, check.Equals, "300")
		f.noETag = true
		_, err = st.Version(ctx, "a b/dump")
		c.Assert(err, check.NotNil)
		f.noETag = false
		c.Assert(st.Remove(ctx, "a b/dump"), check.IsNil)
		version, err = st.Version(ctx, "a b/dump")
		c.Assert(err, check.IsNil)
		c.Assert(version, check.Equals, "")
		c.Assert(st.Remove(ctx, "a b/dump"), check.IsNil)
		_, err = st.Open(ctx, "a b/dump")
		c.Assert(errors.Is(err, ErrObjectNotFound), check.Equals, true)
		for _, size := range []int{5, 95} {
			_, err = st.Upload(ctx, "dump", brokenReader(contentOf(size), io.ErrUnexpectedEOF))
			c.Assert(errors.Is(err, io.ErrUnexpectedEOF), check.Equals, true)
		}
		c.Assert(f.blobs, check.HasLen, 0)
		f.fail = true
		_, err = st.Upload(ctx, "dump", strings.NewReader(contentOf(95)))
		c.Assert(err, check.NotNil)
		c.Assert(st.Remove(ctx, "dump"), check.NotNil)
		_, err = st.Open(ctx, "dump")
		c.Assert(err, check.NotNil)
		_, err = st.Version(ctx, "dump")
		c.Assert(err, check.NotNil)
	}
}

// fakeGCS implements the Cloud Storage requests that gcsStreamer makes.
type fakeGCS struct {
	mu      sync.Mutex
	url     string
	objects map[string][]byte
	partial []byte
	name    string
	fail    bool
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(name string) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"name": name, "bucket": streamBucket, "size": strconv.Itoa(len(f.objects[name])), "generation": "7"})
	}
	name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	q := r.URL.Query()
	switch {
	case f.fail:
		http.Error(w, "no", http.StatusForbidden)
	case q.Get("uploadType") == "multipart":
		// The body holds the metadata, then the content.
		parts := bytes.SplitN(body, []byte("\r\n\r\n"), 3)
		f.objects[q.Get("name")] = parts[2][:bytes.LastIndex(parts[2], []byte("\r\n--"))]
		reply(q.Get("name"))
	case q.Get("uploadType") == "resumable" && q.Get("upload_id") == "":
		f.name, f.partial = q.Get("name"), nil
		w.Header().Set("Location", f.url+r.URL.Path+"?uploadType=resumable&upload_id=1")
	case q.Get("upload_id") != "":
		f.partial = append(f.partial, body...)
		if strings.HasSuffix(r.Header.Get("Content-Range"), "/*") {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(f.partial)-1))
			w.Header().Set("X-Http-Status-Code-Override", "308")
			return
		}
		f.objects[f.name] = f.partial
		reply(f.name)
	case f.objects[name] == nil:
		http.Error(w, "no such object", http.StatusNotFound)
	case r.Method == http.MethodDelete:
		delete(f.objects, name)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(r.URL.Path, "/storage/"):
		reply(name)
	default:
		_, _ = w.Write(f.objects[name])
	}
}

func (s *StreamerSuite) TestGCS(c *check.C) {
	ctx := context.Background()
	f := &fakeGCS{objects: map[string][]byte{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	f.url = srv.URL
	st, err := newGCSStreamerWithOptions(ctx, streamBucket, option.WithoutAuthentication(), option.WithEndpoint(srv.URL+"/storage/v1/"))
	c.Assert(err, check.IsNil)
	for _, size := range []int{1, 1000, gcsChunkSize + 10} {
		want := contentOf(size)
		n, err := st.Upload(ctx, "dump", strings.NewReader(want))
		c.Assert(err, check.IsNil)
		c.Assert(n, check.Equals, int64(size))
		c.Assert(readObject(c, st, "dump") == want, check.Equals, true)
	}
	version, err := st.Version(ctx, "dump")
	c.Assert(err, check.IsNil)
	c.Assert(version, check.Equals, "7")
	c.Assert(st.Remove(ctx, "dump"), check.IsNil)
	version, err = st.Version(ctx, "dump")
	c.Assert(err, check.IsNil)
	c.Assert(version, check.Equals, "")
	c.Assert(st.Remove(ctx, "dump"), check.IsNil)
	_, err = st.Open(ctx, "dump")
	c.Assert(errors.Is(err, ErrObjectNotFound), check.Equals, true)

	for _, size := range []int{5, gcsChunkSize + 10} {
		_, err = st.Upload(ctx, "dump", brokenReader(contentOf(size), io.ErrUnexpectedEOF))
		c.Assert(errors.Is(err, io.ErrUnexpectedEOF), check.Equals, true)
	}
	f.mu.Lock()
	c.Assert(f.objects, check.HasLen, 0)
	f.fail = true
	f.mu.Unlock()
	_, err = st.Upload(ctx, "dump", strings.NewReader("data"))
	c.Assert(err, check.NotNil)
	c.Assert(st.Remove(ctx, "dump"), check.NotNil)
	_, err = st.Open(ctx, "dump")
	c.Assert(err, check.NotNil)
	_, err = st.Version(ctx, "dump")
	c.Assert(err, check.NotNil)
}
