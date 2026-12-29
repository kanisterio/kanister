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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"gopkg.in/check.v1"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/datasocket"
	"github.com/kanisterio/kanister/pkg/objectstore"
	"github.com/kanisterio/kanister/pkg/testutil/fakes3"
)

func Test(t *testing.T) { check.TestingT(t) }

type JobSuite struct {
	s3 *fakes3.Server
}

var _ = check.Suite(&JobSuite{})

const testBucket = "backups"

func (s *JobSuite) SetUpTest(c *check.C) {
	s.s3 = fakes3.New(testBucket)
}

func (s *JobSuite) TearDownTest(c *check.C) {
	s.s3.Close()
}

func writeJSON(c *check.C, path string, v any) {
	data, err := json.Marshal(v)
	c.Assert(err, check.IsNil)
	c.Assert(os.WriteFile(path, data, 0o600), check.IsNil)
}

// newJob returns a job that uses the test server.
func (s *JobSuite) newJob(c *check.C, op Operation, path string) (*Job, *bytes.Buffer) {
	dir := c.MkDir()
	log := &bytes.Buffer{}
	creds := filepath.Join(dir, CredentialsFile)
	writeJSON(c, creds, Credentials{Storage: &objectstore.Secret{
		Type: objectstore.SecretTypeAwsAccessKey,
		Aws:  &objectstore.SecretAws{AccessKeyID: fakes3.AccessKeyID, SecretAccessKey: fakes3.SecretAccessKey},
	}})
	return &Job{
		Config: &Config{
			Operation: op,
			Location: crv1alpha1.Location{
				Type:     crv1alpha1.LocationTypeS3Compliant,
				Bucket:   testBucket,
				Endpoint: s.s3.URL,
				Prefix:   "prefix",
				Region:   "us-east-1",
			},
			Path: path,
		},
		CredentialsPath: creds,
		Socket:          filepath.Join(dir, "data.sock"),
		Marker:          filepath.Join(dir, "started"),
		Log:             log,
	}, log
}

// serve runs a job while use is called, and returns the job's result.
func serve(c *check.C, job *Job, log *bytes.Buffer, use func(client *datasocket.Client)) *Result {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- job.Run(ctx) }()
	client := datasocket.NewClient(job.Socket)
	for i := 0; client.Health(ctx) != nil; i++ {
		c.Assert(i < 500, check.Equals, true)
		time.Sleep(10 * time.Millisecond)
	}
	use(client)
	cancel()
	c.Assert(<-done, check.IsNil)
	result, err := FindResult(log)
	c.Assert(err, check.IsNil)
	return result
}

func upload(client *datasocket.Client, r io.Reader) error {
	return client.Upload(context.Background(), io.NopCloser(r))
}

func (s *JobSuite) TestBackupAndRestore(c *check.C) {
	want := strings.Repeat("row\n", 5000000) // Larger than one part of an upload.
	job, log := s.newJob(c, OperationBackup, "orders/dump")
	res := serve(c, job, log, func(client *datasocket.Client) {
		c.Assert(upload(client, strings.NewReader(want)), check.IsNil)
	})
	c.Assert(res, check.DeepEquals, &Result{Path: "orders/dump", Size: int64(len(want))})
	c.Assert(res.Succeeded(), check.Equals, true)
	c.Assert(s.s3.Keys(testBucket), check.DeepEquals, []string{"prefix/orders/dump"})

	job, log = s.newJob(c, OperationRestore, "orders/dump")
	res = serve(c, job, log, func(client *datasocket.Client) {
		r, err := client.Download(context.Background())
		c.Assert(err, check.IsNil)
		got, err := io.ReadAll(r)
		c.Assert(err, check.IsNil)
		c.Assert(string(got) == want, check.Equals, true)
	})
	c.Assert(res, check.DeepEquals, &Result{Path: "orders/dump", Size: int64(len(want))})
}

func (s *JobSuite) TestFailedBackupsLeaveNoObject(c *check.C) {
	broken := errors.New("the command failed")
	for _, tc := range []struct {
		body   io.Reader
		reason Reason
	}{
		{strings.NewReader(""), ReasonNoData},
		// The client may not even send a request if less than this breaks.
		{io.MultiReader(strings.NewReader(strings.Repeat("part", 10000)), iotest.ErrReader(broken)), ReasonStreamBroken},
		{io.MultiReader(strings.NewReader(strings.Repeat("part", 3000000)), iotest.ErrReader(broken)), ReasonStreamBroken},
	} {
		job, log := s.newJob(c, OperationBackup, "dump")
		res := serve(c, job, log, func(client *datasocket.Client) {
			c.Check(upload(client, tc.body), check.NotNil)
			// The client can give up before the job has seen the request.
			for i := 0; i < 500; i++ {
				if _, err := os.Stat(job.Marker); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
		c.Check(res.Succeeded(), check.Equals, false)
		c.Check(res.Reason, check.Equals, tc.reason)
	}
	job, _ := s.newJob(c, OperationBackup, "dump")
	_, err := job.saveStream(context.Background(), iotest.ErrReader(broken))
	c.Assert(reasonOf(err), check.Equals, ReasonStreamBroken)
	c.Assert(errors.Is(err, broken), check.Equals, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = job.saveStream(ctx, strings.NewReader("data"))
	c.Assert(reasonOf(err), check.Equals, ReasonStreamBroken)
	c.Assert(s.s3.Keys(testBucket), check.HasLen, 0)
	c.Assert(s.s3.OpenUploads(), check.Equals, 0)
}

func (s *JobSuite) TestStorageErrors(c *check.C) {
	s.s3.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Has("location") {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body)
		fakes3.Fail(w, http.StatusForbidden, "AccessDenied: "+fakes3.SecretAccessKey+" https://x?sig=abc%2F&amp;y")
		return true
	}
	job, log := s.newJob(c, OperationBackup, "dump")
	res := serve(c, job, log, func(client *datasocket.Client) {
		c.Check(upload(client, strings.NewReader("data")), check.ErrorMatches, ".*502 Bad Gateway: Upload failed\n")
	})
	c.Assert(res.Reason, check.Equals, ReasonUploadFailed)
	c.Assert(res.Message, check.Matches, `(?s).*AccessDenied: \[redacted\] https://x\?sig=\[redacted\].*`)

	job, log = s.newJob(c, OperationRestore, "dump")
	res = serve(c, job, log, func(client *datasocket.Client) {
		_, err := client.Download(context.Background())
		c.Check(err, check.ErrorMatches, ".*502 Bad Gateway: Download failed\n")
	})
	c.Assert(res.Reason, check.Equals, ReasonDownloadFailed)
}

func (s *JobSuite) TestUnusableConfiguration(c *check.C) {
	job, log := s.newJob(c, OperationBackup, "dump")
	job.Config.Location.Type = "tape"
	res := serve(c, job, log, func(client *datasocket.Client) {
		c.Check(upload(client, strings.NewReader("data")), check.NotNil)
	})
	c.Assert(res.Reason, check.Equals, ReasonUploadFailed)

	job, log = s.newJob(c, OperationRestore, "dump")
	c.Assert(os.Remove(job.CredentialsPath), check.IsNil)
	res = serve(c, job, log, func(client *datasocket.Client) {
		_, err := client.Download(context.Background())
		c.Check(err, check.NotNil)
	})
	c.Assert(res.Reason, check.Equals, ReasonDownloadFailed)

	job, log = s.newJob(c, "shred", "dump")
	c.Assert(job.Run(context.Background()), check.ErrorMatches, "Unknown operation.*")
	res, err := FindResult(log)
	c.Assert(err, check.IsNil)
	c.Assert(res.Reason, check.Equals, ReasonInternal)
}

func (s *JobSuite) TestRestoreThatIsNotReadToTheEnd(c *check.C) {
	s.s3.Put(testBucket, "prefix/dump", bytes.Repeat([]byte("data"), 5000000))
	job, log := s.newJob(c, OperationRestore, "dump")
	res := serve(c, job, log, func(client *datasocket.Client) {
		r, err := client.Download(context.Background())
		c.Assert(err, check.IsNil)
		_, err = io.ReadFull(r, make([]byte, 10))
		c.Assert(err, check.IsNil)
		c.Assert(r.Close(), check.IsNil)
	})
	c.Assert(res.Reason, check.Equals, ReasonStreamBroken)
}

func (s *JobSuite) TestRestoreOfAnObjectThatBreaksOff(c *check.C) {
	job, log := s.newJob(c, OperationRestore, "dump")
	s.s3.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Has("location") {
			return false
		}
		w.Header().Set("Content-Length", "100")
		if r.Header.Get("Range") == "" {
			_, _ = io.WriteString(w, "part")
			w.(http.Flusher).Flush()
		}
		panic(http.ErrAbortHandler)
	}
	res := serve(c, job, log, func(client *datasocket.Client) {
		r, err := client.Download(context.Background())
		if err == nil {
			_, err = io.ReadAll(r)
		}
		c.Assert(err, check.NotNil)
	})
	c.Assert(res.Reason, check.Equals, ReasonDownloadFailed)
}

func (s *JobSuite) TestRedact(c *check.C) {
	path := filepath.Join(c.MkDir(), CredentialsFile)
	job := &Job{CredentialsPath: path}
	c.Assert(job.redact("plain"), check.Equals, "plain")
	writeJSON(c, path, Credentials{Storage: &objectstore.Secret{
		Azure: &objectstore.SecretAzure{StorageKey: "azkey"},
		Gcp:   &objectstore.SecretGcp{ServiceKey: "gcpkey"},
	}})
	c.Assert(job.redact("azkey and gcpkey"), check.Equals, "[redacted] and [redacted]")
}

func (s *JobSuite) TestFiles(c *check.C) {
	path := filepath.Join(c.MkDir(), ConfigFile)
	_, err := ReadConfig(path)
	c.Assert(err, check.NotNil)
	c.Assert(os.WriteFile(path, []byte(`{"storage": "s3cret`), 0o600), check.IsNil)
	_, err = ReadCredentials(path)
	c.Assert(err, check.ErrorMatches, "The job file isn't valid.*")
	c.Assert(strings.Contains(err.Error(), "s3cret"), check.Equals, false)
	want := &Config{Operation: OperationBackup, Path: "p"}
	writeJSON(c, path, want)
	got, err := ReadConfig(path)
	c.Assert(err, check.IsNil)
	c.Assert(got, check.DeepEquals, want)
}

func (s *JobSuite) TestFindResult(c *check.C) {
	res, err := FindResult(strings.NewReader("starting\nstill going"))
	c.Assert(err, check.IsNil)
	c.Assert(res, check.IsNil)
	c.Assert(res.Succeeded(), check.Equals, false)

	var log bytes.Buffer
	log.WriteString(strings.Repeat("x", 3*maxLogLine) + "\nunfinished line")
	c.Assert(WriteResult(&log, &Result{Path: "first"}), check.IsNil)
	c.Assert(WriteResult(&log, &Result{Path: "second\n"}), check.IsNil)
	log.WriteString("more\n")
	res, err = FindResult(&log)
	c.Assert(err, check.IsNil)
	c.Assert(res, check.DeepEquals, &Result{Path: "second\n"})

	_, err = FindResult(strings.NewReader(resultPrefix + " {oops\n"))
	c.Assert(err, check.NotNil)
	_, err = FindResult(iotest.ErrReader(errors.New("gone")))
	c.Assert(err, check.NotNil)
	c.Assert(WriteResult(failingWriter{}, &Result{}), check.NotNil)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func (s *JobSuite) TestReportFailsIfTheLogDoes(c *check.C) {
	job := &Job{Log: failingWriter{}}
	c.Assert(job.report(&Result{}, nil), check.ErrorMatches, "disk full")
	// Only the first result is written.
	c.Assert(job.report(&Result{}, nil), check.IsNil)
	f := &Failure{Reason: ReasonNoData, Err: io.EOF}
	c.Assert(f, check.ErrorMatches, "NoData: EOF")
	c.Assert(errors.Is(f, io.EOF), check.Equals, true)
}
