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
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/virtualfs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/snapshot"
	"gopkg.in/check.v1"

	"github.com/kanisterio/kanister/pkg/objectstore"
	"github.com/kanisterio/kanister/pkg/testutil/fakes3"
)

func Test(t *testing.T) { check.TestingT(t) }

type DirectSuite struct {
	server *fakes3.Server
}

var _ = check.Suite(&DirectSuite{})

const bucket = "bucket"

func (s *DirectSuite) SetUpTest(c *check.C) {
	s.server = fakes3.New(bucket)
}

func (s *DirectSuite) TearDownTest(c *check.C) {
	s.server.Close()
}

func s3Secret() *objectstore.Secret {
	return &objectstore.Secret{Type: objectstore.SecretTypeAwsAccessKey, Aws: &objectstore.SecretAws{
		AccessKeyID: fakes3.AccessKeyID, SecretAccessKey: fakes3.SecretAccessKey,
	}}
}

func (s *DirectSuite) location() *Location {
	return &Location{
		Provider: objectstore.ProviderConfig{Type: objectstore.ProviderTypeS3, Endpoint: s.server.URL, Region: "us-east-1"},
		Bucket:   bucket,
		Path:     "prefix/kopia/orders",
		Secret:   objectstore.StaticSecret(s3Secret()),
	}
}

func (s *DirectSuite) open(c *check.C, options Options) (*Repository, error) {
	if options.Dir == "" {
		options.Dir = c.MkDir()
	}
	if options.Password == "" {
		options.Password = "password"
	}
	ctx := context.Background()
	if s.server.Intercept != nil {
		// Kopia repeats refused requests for a long time.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
	}
	return Open(ctx, s.location(), options)
}

func (s *DirectSuite) mustOpen(c *check.C, options Options) *Repository {
	r, err := s.open(c, options)
	c.Assert(err, check.IsNil)
	return r
}

func read(c *check.C, r *Repository, id string) []byte {
	in, err := r.OpenStream(context.Background(), id)
	c.Assert(err, check.IsNil)
	defer func() { c.Assert(in.Close(), check.IsNil) }()
	data, err := io.ReadAll(in)
	c.Assert(err, check.IsNil)
	return data
}

func (s *DirectSuite) TestStream(c *check.C) {
	ctx := context.Background()
	_, err := s.open(c, Options{})
	c.Assert(err, check.Equals, ErrNoRepository)

	data := make([]byte, 30<<20)
	_, _ = rand.New(rand.NewSource(1)).Read(data)
	r := s.mustOpen(c, Options{Create: true})
	first, err := r.SaveStream(ctx, "kopia/orders", map[string]string{"job": "one"}, bytes.NewReader(data))
	c.Assert(err, check.IsNil)
	c.Assert(first.Size, check.Equals, int64(len(data)))
	c.Assert(r.Close(ctx), check.IsNil)
	stored := s.size()

	// The second backup is only a little different, so it needs little space.
	r = s.mustOpen(c, Options{Create: true})
	second, err := r.SaveStream(ctx, "kopia/orders", map[string]string{"job": "two"}, io.MultiReader(bytes.NewReader(data), strings.NewReader("more")))
	c.Assert(err, check.IsNil)
	c.Assert(second.Size, check.Equals, int64(len(data)+4))
	c.Assert(r.Close(ctx), check.IsNil)
	c.Assert(s.size()-stored < 10<<20, check.Equals, true)

	r = s.mustOpen(c, Options{ReadOnly: true})
	c.Assert(bytes.Equal(read(c, r, first.ID), data), check.Equals, true)
	c.Assert(bytes.Equal(read(c, r, second.ID), append(data, "more"...)), check.Equals, true)
	c.Assert(r.Delete(ctx, first.ID), check.NotNil)
	c.Assert(r.Close(ctx), check.IsNil)

	r = s.mustOpen(c, Options{})
	c.Assert(r.Delete(ctx, first.ID), check.IsNil)
	c.Assert(r.Delete(ctx, first.ID), check.IsNil)
	c.Assert(r.DeleteTagged(ctx, "job", "other"), check.IsNil)
	_, err = r.OpenStream(ctx, first.ID)
	c.Assert(err, check.Equals, ErrNoSnapshot)
	c.Assert(bytes.Equal(read(c, r, second.ID), append(data, "more"...)), check.Equals, true)
	c.Assert(r.DeleteTagged(ctx, "job", "two"), check.IsNil)
	_, err = r.OpenStream(ctx, second.ID)
	c.Assert(err, check.Equals, ErrNoSnapshot)
	c.Assert(r.Close(ctx), check.IsNil)
	for _, key := range s.server.Keys(bucket) {
		c.Assert(strings.HasPrefix(key, "prefix/kopia/orders/"), check.Equals, true, check.Commentf(key))
	}
}

func (s *DirectSuite) size() int {
	size := 0
	for _, key := range s.server.Keys(bucket) {
		data, _ := s.server.Object(bucket, key)
		size += len(data)
	}
	return size
}

func (s *DirectSuite) TestBrokenStreamSavesNothing(c *check.C) {
	ctx := context.Background()
	r := s.mustOpen(c, Options{Create: true})
	defer r.Close(ctx) //nolint:errcheck
	broken := errors.New("connection lost")
	_, err := r.SaveStream(ctx, "x", map[string]string{"job": "one"}, io.MultiReader(strings.NewReader("begin"), iotest.ErrReader(broken)))
	c.Assert(err, check.ErrorMatches, "(?s).*1 files couldn't be read: stream .*connection lost.*")

	canceled, cancel := context.WithCancel(ctx)
	_, err = r.SaveStream(canceled, "x", nil, readerFunc(func(p []byte) (int, error) {
		cancel()
		return 0, canceled.Err()
	}))
	c.Assert(err, check.NotNil)
	ids, err := r.FindManifests(ctx, map[string]string{"type": "snapshot"})
	c.Assert(err, check.IsNil)
	c.Assert(ids, check.HasLen, 0)
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func (s *DirectSuite) TestFirstRunsAtTheSameTime(c *check.C) {
	ctx := context.Background()
	var wg sync.WaitGroup
	ids, errs := make([]string, 4), make([]error, 4)
	for i := range ids {
		dir := c.MkDir()
		wg.Go(func() {
			r, err := Open(ctx, s.location(), Options{Password: "password", Dir: dir, Create: true})
			if err != nil {
				errs[i] = err
				return
			}
			snap, err := r.SaveStream(ctx, "x", nil, strings.NewReader(strings.Repeat("x", i+1)))
			if err != nil {
				errs[i] = err
				return
			}
			ids[i], errs[i] = snap.ID, r.Close(ctx)
		})
	}
	wg.Wait()
	for i := range ids {
		c.Assert(errs[i], check.IsNil)
		c.Assert(string(read(c, s.mustOpen(c, Options{}), ids[i])), check.Equals, strings.Repeat("x", i+1))
	}
}

func (s *DirectSuite) TestCreateWaitsForAnotherRun(c *check.C) {
	// The other run has stored only the first of two blobs.
	r := s.mustOpen(c, Options{Create: true})
	c.Assert(r.Close(context.Background()), check.IsNil)
	key := "prefix/kopia/orders/kopia.repository"
	data, _ := s.server.Object(bucket, key)
	c.Assert(s.request(http.MethodDelete, key), check.IsNil)
	time.AfterFunc(100*time.Millisecond, func() { s.server.Put(bucket, key, data) })
	r = s.mustOpen(c, Options{Create: true})
	c.Assert(r.Close(context.Background()), check.IsNil)

	c.Assert(s.request(http.MethodDelete, key), check.IsNil)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := Open(ctx, s.location(), Options{Password: "password", Dir: c.MkDir(), Create: true})
	c.Assert(err, check.NotNil)
}

func (s *DirectSuite) TestRepositoryIsNeverCreated(c *check.C) {
	defer func(d time.Duration) { createWait = d }(createWait)
	createWait = 100 * time.Millisecond
	c.Assert(s.mustOpen(c, Options{Create: true}).Close(context.Background()), check.IsNil)
	key := "prefix/kopia/orders/kopia.repository"
	c.Assert(s.request(http.MethodDelete, key), check.IsNil)
	_, err := s.open(c, Options{Create: true})
	c.Assert(err, check.ErrorMatches, "The repository couldn't be created.*")

	// The storage fails while this run waits for the other one.
	reads := 0
	s.server.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "kopia.blobcfg") && !strings.HasSuffix(r.URL.Path, "kopia.repository") {
			return false
		}
		if reads++; reads < 4 {
			return false
		}
		fakes3.Fail(w, http.StatusForbidden, "AccessDenied")
		return true
	}
	_, err = s.open(c, Options{Create: true})
	c.Assert(errors.Is(err, ErrStorage), check.Equals, true, check.Commentf("%v", err))
}

func (s *DirectSuite) TestStorageFailsLater(c *check.C) {
	ctx := context.Background()
	r := s.mustOpen(c, Options{Create: true})
	snap, err := r.SaveStream(ctx, "x", nil, strings.NewReader("data"))
	c.Assert(err, check.IsNil)
	c.Assert(r.Close(ctx), check.IsNil)
	r = s.mustOpen(c, Options{})
	s.server.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Fail(w, http.StatusForbidden, "AccessDenied")
		return true
	}
	// Kopia repeats requests for a long time.
	limited := func(f func(context.Context) error) error {
		ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		return f(ctx)
	}
	c.Assert(limited(func(ctx context.Context) error {
		_, err := r.SaveStream(ctx, "x", nil, strings.NewReader("other data"))
		return err
	}), check.NotNil)
	c.Assert(limited(func(ctx context.Context) error {
		_, err := r.OpenStream(ctx, snap.ID)
		return err
	}), check.NotNil)
	c.Assert(limited(func(ctx context.Context) error { return r.Delete(ctx, snap.ID) }), check.NotNil)
}

func (s *DirectSuite) TestSnapshotsOfOthers(c *check.C) {
	ctx := context.Background()
	r := s.mustOpen(c, Options{Create: true})
	defer r.Close(ctx) //nolint:errcheck
	for _, root := range []fs.Directory{
		virtualfs.NewStaticDirectory("x", nil),
		virtualfs.NewStaticDirectory("x", []fs.Entry{virtualfs.NewStaticDirectory(streamFile, nil)}),
	} {
		snap, err := r.save(ctx, "x", nil, root, nil)
		c.Assert(err, check.IsNil)
		_, err = r.OpenStream(ctx, snap.ID)
		c.Assert(err, check.ErrorMatches, "The snapshot isn't one of a stream.*")
	}
}

func (s *DirectSuite) TestComplete(c *check.C) {
	manifest := func(d *fs.DirectorySummary) *snapshot.Manifest {
		return &snapshot.Manifest{RootEntry: &snapshot.DirEntry{DirSummary: d}}
	}
	c.Assert(complete(manifest(&fs.DirectorySummary{})), check.IsNil)
	c.Assert(complete(&snapshot.Manifest{}), check.ErrorMatches, "The snapshot has no summary")
	c.Assert(complete(&snapshot.Manifest{IncompleteReason: "canceled"}), check.ErrorMatches, "The snapshot is incomplete: canceled")
	d := &fs.DirectorySummary{FatalErrorCount: 3, IgnoredErrorCount: 4}
	for i := range 7 {
		d.FailedEntries = append(d.FailedEntries, &fs.EntryWithError{EntryPath: strconv.Itoa(i), Error: "no"})
	}
	c.Assert(complete(manifest(d)), check.ErrorMatches, `7 files couldn't be read: 0 \(no\), .*, 4 \(no\)`)
}

type recorder struct {
	blob.Storage
	options blob.PutOptions
}

func (r *recorder) PutBlob(_ context.Context, _ blob.ID, _ blob.Bytes, options blob.PutOptions) error {
	r.options = options
	return nil
}

// Azure and GCS check themselves that a blob is new.
func (s *DirectSuite) TestCreateWithOtherProviders(c *check.C) {
	r := &recorder{}
	location := s.location()
	location.Provider.Type = objectstore.ProviderTypeGCS
	st := &storage{location: location, current: r, checked: time.Now(), checkInterval: time.Hour}
	for id, want := range map[blob.ID]bool{"kopia.repository": true, "kopia.blobcfg": true, "p123": false} {
		c.Assert(st.PutBlob(context.Background(), id, nil, blob.PutOptions{}), check.IsNil)
		c.Assert(r.options.DoNotRecreate, check.Equals, want)
	}
}

func (s *DirectSuite) TestOpenServerFails(c *check.C) {
	_, err := OpenServer(context.Background(), Server{URL: "https://localhost:1", Cert: "none"}, Options{Dir: c.MkDir()})
	c.Assert(err, check.NotNil)
}

func (s *DirectSuite) request(method, key string) error {
	req, err := http.NewRequest(method, s.server.URL+"/"+bucket+"/"+key, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (s *DirectSuite) TestOpenFails(c *check.C) {
	ctx := context.Background()
	c.Assert(s.mustOpen(c, Options{Create: true}).Close(ctx), check.IsNil)
	_, err := s.open(c, Options{Password: "wrong"})
	c.Assert(errors.Is(err, repo.ErrInvalidPassword), check.Equals, true, check.Commentf("%v", err))
	c.Assert(errors.Is(err, ErrStorage), check.Equals, false)

	s.server.Put(bucket, "prefix/kopia/orders/kopia.repository", []byte("damaged"))
	_, err = s.open(c, Options{})
	c.Assert(err, check.NotNil)
	c.Assert(errors.Is(err, ErrStorage), check.Equals, false, check.Commentf("%v", err))

	refuse := func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Fail(w, http.StatusForbidden, "InvalidAccessKeyId")
		return true
	}
	s.server.Intercept = refuse
	_, err = s.open(c, Options{})
	c.Assert(errors.Is(err, ErrStorage), check.Equals, true, check.Commentf("%v", err))
	s.server.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "kopia.repository") && refuse(w, r)
	}
	_, err = s.open(c, Options{})
	c.Assert(errors.Is(err, ErrStorage), check.Equals, true, check.Commentf("%v", err))
}

func (s *DirectSuite) TestNewCredentials(c *check.C) {
	ctx := context.Background()
	key := "first"
	var used string
	s.server.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		used = r.Header.Get("Authorization")
		return false
	}
	var secretErr error
	location := s.location()
	location.Secret = func(context.Context) (*objectstore.Secret, error) {
		secret := s3Secret()
		secret.Aws.AccessKeyID = key
		return secret, secretErr
	}
	st, err := newStorage(ctx, location)
	c.Assert(err, check.IsNil)
	defer st.forget()
	request := func() error {
		_, err := st.GetMetadata(ctx, "x")
		if errors.Is(err, blob.ErrBlobNotFound) {
			return nil
		}
		return err
	}
	c.Assert(request(), check.IsNil)
	c.Assert(used, check.Matches, ".*Credential=first/.*")
	key = "second"
	c.Assert(request(), check.IsNil)
	c.Assert(used, check.Matches, ".*Credential=first/.*")
	st.checkInterval = 0
	c.Assert(request(), check.IsNil)
	c.Assert(used, check.Matches, ".*Credential=second/.*")
	current := st.current
	c.Assert(request(), check.IsNil)
	c.Assert(st.current, check.Equals, current)

	secretErr = errors.New("no secret")
	c.Assert(request(), check.ErrorMatches, "no secret")
	c.Assert(st.lastFailure(), check.ErrorMatches, "no secret")
	c.Assert(st.ExtendBlobRetention(ctx, "x", blob.ExtendOptions{}), check.ErrorMatches, "no secret")
	secretErr = nil
	location.Provider.Endpoint = "no endpoint"
	key = "third"
	c.Assert(request(), check.ErrorMatches, "Kopia can't use the endpoint.*")
}

func (s *DirectSuite) TestProviders(c *check.C) {
	ctx := context.Background()
	azure := &objectstore.Secret{Azure: &objectstore.SecretAzure{StorageAccount: "account", StorageKey: "not base64!"}}
	for _, tc := range []struct {
		provider objectstore.ProviderType
		secret   *objectstore.Secret
		err      string
	}{
		{objectstore.ProviderTypeS3, nil, "There are no storage credentials"},
		{objectstore.ProviderTypeS3, azure, "The storage credentials don't fit.*"},
		{objectstore.ProviderTypeAzure, azure, "opening azure service.*"},
		{objectstore.ProviderTypeAzure, &objectstore.Secret{Azure: &objectstore.SecretAzure{EnvironmentName: "moon"}}, "Unknown Azure environment.*"},
		{objectstore.ProviderTypeGCS, &objectstore.Secret{Gcp: &objectstore.SecretGcp{ServiceKey: "{}"}}, "unable to create GCS client.*"},
	} {
		location := s.location()
		location.Provider.Type = tc.provider
		_, err := location.open(ctx, tc.secret)
		c.Assert(err, check.ErrorMatches, "(?s)"+tc.err)
	}

	location := &Location{Bucket: "b", Path: "/../a//b/", Provider: objectstore.ProviderConfig{SkipSSLVerify: true}}
	options, err := location.s3Options(&objectstore.SecretAws{SessionToken: "token"})
	c.Assert(err, check.IsNil)
	c.Assert(options.Endpoint, check.Equals, "s3.amazonaws.com")
	c.Assert(options.DoNotUseTLS, check.Equals, false)
	c.Assert(options.DoNotVerifyTLS, check.Equals, true)
	c.Assert(options.Prefix, check.Equals, "a/b/")
	c.Assert(options.SessionToken, check.Equals, "token")

	// A configuration file is only good for the process that wrote it.
	_, err = blob.NewStorage(ctx, blob.ConnectionInfo{Type: storageType, Config: &reference{ID: "none"}}, false)
	c.Assert(err, check.ErrorMatches, "The storage of the repository isn't open")
}
