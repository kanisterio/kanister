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
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing/iotest"
	"time"

	"gopkg.in/check.v1"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/datasocket"
	"github.com/kanisterio/kanister/pkg/testutil/fakes3"
)

const repositoryPassword = "repository-password"

func (s *JobSuite) newKopiaJob(c *check.C, op Operation, k Kopia) (*Job, *bytes.Buffer) {
	job, log := s.newJob(c, op, "kopia/orders")
	job.Config.Kopia = &k
	job.CacheDir = c.MkDir()
	setPassword(c, job, repositoryPassword)
	return job, log
}

func setPassword(c *check.C, job *Job, password string) {
	creds, err := ReadCredentials(job.CredentialsPath)
	c.Assert(err, check.IsNil)
	creds.KopiaPassword = password
	writeJSON(c, job.CredentialsPath, creds)
}

func (s *JobSuite) backUp(c *check.C, name, data string) *Result {
	job, log := s.newKopiaJob(c, OperationBackup, Kopia{Job: name, ActionSet: "kanister/backup-1"})
	return serve(c, job, log, func(client *datasocket.Client) {
		c.Assert(upload(client, strings.NewReader(data)), check.IsNil)
	})
}

// restore returns what the client got, and the result of the job.
func (s *JobSuite) restore(c *check.C, id string) (string, *Result) {
	job, log := s.newKopiaJob(c, OperationRestore, Kopia{Snapshot: id})
	var got []byte
	res := serve(c, job, log, func(client *datasocket.Client) {
		if r, err := client.Download(context.Background()); err == nil {
			got, _ = io.ReadAll(r)
		}
	})
	return string(got), res
}

func remove(c *check.C, job *Job, log *bytes.Buffer) *Result {
	err := job.Run(context.Background())
	res, findErr := FindResult(log)
	c.Assert(findErr, check.IsNil)
	c.Assert(err == nil, check.Equals, res.Succeeded())
	return res
}

func (s *JobSuite) TestKopia(c *check.C) {
	first := s.backUp(c, "one", "first backup")
	c.Assert(first.Snapshot, check.Not(check.Equals), "")
	c.Assert(first, check.DeepEquals, &Result{Path: "kopia/orders", Size: 12, Snapshot: first.Snapshot})
	second := s.backUp(c, "two", "second backup")
	for _, key := range s.s3.Keys(testBucket) {
		c.Assert(strings.HasPrefix(key, "prefix/kopia/orders/"), check.Equals, true)
	}
	got, res := s.restore(c, first.Snapshot)
	c.Assert(got, check.Equals, "first backup")
	c.Assert(res, check.DeepEquals, &Result{Path: "kopia/orders", Size: 12})

	job, log := s.newKopiaJob(c, OperationDelete, Kopia{Snapshot: first.Snapshot})
	c.Assert(remove(c, job, log), check.DeepEquals, &Result{Path: "kopia/orders", Snapshot: first.Snapshot})
	_, res = s.restore(c, first.Snapshot)
	c.Assert(res.Reason, check.Equals, ReasonDownloadFailed)

	// A failed job is known only by its name.
	job, log = s.newKopiaJob(c, OperationDelete, Kopia{Job: "two"})
	c.Assert(remove(c, job, log).Succeeded(), check.Equals, true)
	_, res = s.restore(c, second.Snapshot)
	c.Assert(res.Reason, check.Equals, ReasonDownloadFailed)
}

func (s *JobSuite) TestBrokenStreamLeavesNoSnapshot(c *check.C) {
	good := s.backUp(c, "one", "good")
	job, log := s.newKopiaJob(c, OperationBackup, Kopia{Job: "two"})
	res := serve(c, job, log, func(client *datasocket.Client) {
		// The client may send nothing at all if there is less than a buffer.
		r := io.MultiReader(strings.NewReader(strings.Repeat("half", 100000)), iotest.ErrReader(errors.New("the command failed")))
		c.Assert(upload(client, r), check.NotNil)
	})
	c.Assert(res.Reason, check.Equals, ReasonStreamBroken)

	job, _ = s.newKopiaJob(c, OperationRestore, Kopia{})
	rep, err := job.openRepository(context.Background(), ReasonDownloadFailed)
	c.Assert(err, check.IsNil)
	snapshots, err := rep.FindManifests(context.Background(), map[string]string{"type": "snapshot"})
	c.Assert(err, check.IsNil)
	c.Assert(snapshots, check.HasLen, 1)
	c.Assert(string(snapshots[0].ID), check.Equals, good.Snapshot)
	c.Assert(snapshots[0].Labels["tag:"+TagJob], check.Equals, "one")
	c.Assert(snapshots[0].Labels["tag:"+TagActionSet], check.Equals, "kanister/backup-1")
}

func (s *JobSuite) TestKopiaFailures(c *check.C) {
	backup := func(change func(job *Job)) *Result {
		job, log := s.newKopiaJob(c, OperationBackup, Kopia{Job: "x"})
		change(job)
		return serve(c, job, log, func(client *datasocket.Client) {
			c.Assert(upload(client, strings.NewReader("data")), check.NotNil)
		})
	}
	// Nothing was created yet.
	_, res := s.restore(c, "none")
	c.Assert(res.Reason, check.Equals, ReasonRepositoryUnavailable)
	job, log := s.newKopiaJob(c, OperationDelete, Kopia{Snapshot: "none"})
	c.Assert(remove(c, job, log).Reason, check.Equals, ReasonRepositoryUnavailable)
	job, log = s.newKopiaJob(c, OperationDelete, Kopia{Job: "none"})
	c.Assert(remove(c, job, log).Succeeded(), check.Equals, true)

	s.backUp(c, "one", "good")
	res = backup(func(job *Job) { setPassword(c, job, "wrong-password") })
	c.Assert(res.Reason, check.Equals, ReasonRepositoryUnavailable)
	c.Assert(res.Message, check.Not(check.Matches), "(?s).*wrong-password.*")
	res = backup(func(job *Job) { job.CacheDir = "/does/not/exist" })
	c.Assert(res.Reason, check.Equals, ReasonUploadFailed)
	res = backup(func(job *Job) { job.Config.Location.Type = "tape" })
	c.Assert(res.Reason, check.Equals, ReasonRepositoryUnavailable)

	s.s3.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Fail(w, http.StatusForbidden, "InvalidAccessKeyId")
		return true
	}
	c.Assert(backup(func(*Job) {}).Reason, check.Equals, ReasonUploadFailed)
	_, res = s.restore(c, "none")
	c.Assert(res.Reason, check.Equals, ReasonDownloadFailed)
	job, log = s.newKopiaJob(c, OperationDelete, Kopia{Snapshot: "none"})
	c.Assert(remove(c, job, log).Reason, check.Equals, ReasonDeleteFailed)

	job, log = s.newKopiaJob(c, OperationDelete, Kopia{})
	c.Assert(remove(c, job, log).Reason, check.Equals, ReasonInternal)
	job, log = s.newJob(c, OperationDelete, "object")
	c.Assert(remove(c, job, log).Reason, check.Equals, ReasonInternal)
	job, log = s.newKopiaJob(c, OperationDelete, Kopia{Job: "x"})
	job.CredentialsPath = "/does/not/exist"
	c.Assert(remove(c, job, log).Reason, check.Equals, ReasonInternal)
}

// TestKopiaServer needs the kopia program.
func (s *JobSuite) TestKopiaServer(c *check.C) {
	kopia, err := exec.LookPath("kopia")
	if err != nil {
		c.Skip("the kopia program isn't installed")
	}
	dir := c.MkDir()
	run := func(args ...string) string {
		cmd := exec.Command(kopia, append(args, "--config-file="+filepath.Join(dir, "config"))...)
		cmd.Env = append(os.Environ(), "KOPIA_PASSWORD="+repositoryPassword, "KOPIA_CHECK_FOR_UPDATES=false", "HOME="+dir)
		out, err := cmd.CombinedOutput()
		c.Assert(err, check.IsNil, check.Commentf("%s", out))
		return string(out)
	}
	// The program can read a repository that a job has created.
	direct := s.backUp(c, "one", "direct backup")
	u, err := url.Parse(s.s3.URL)
	c.Assert(err, check.IsNil)
	run("repository", "connect", "s3", "--bucket="+testBucket, "--prefix=prefix/kopia/orders/", "--endpoint="+u.Host, "--disable-tls",
		"--access-key="+fakes3.AccessKeyID, "--secret-access-key="+fakes3.SecretAccessKey, "--region=us-east-1",
		"--cache-directory="+filepath.Join(dir, "cache"), "--override-username=admin", "--override-hostname=host")
	c.Assert(run("snapshot", "list", "--all", "--tags=kanister-job:one"), check.Matches, "(?s).*kanister@kanister:/kopia/orders.*")
	out := filepath.Join(dir, "restored")
	run("snapshot", "restore", direct.Snapshot, out)
	data, err := os.ReadFile(filepath.Join(out, "stream"))
	c.Assert(err, check.IsNil)
	c.Assert(string(data), check.Equals, "direct backup")

	run("server", "users", "add", "orders@kanister", "--user-password=user-password")
	cert := filepath.Join(dir, "cert")
	server := exec.Command(kopia, "server", "start", "--address=127.0.0.1:0", "--tls-generate-cert", "--tls-cert-file="+cert,
		"--tls-key-file="+filepath.Join(dir, "key"), "--server-username=admin", "--server-password=admin", "--config-file="+filepath.Join(dir, "config"))
	server.Env = append(os.Environ(), "KOPIA_PASSWORD="+repositoryPassword, "KOPIA_CHECK_FOR_UPDATES=false", "HOME="+dir)
	stderr, err := server.StderrPipe()
	c.Assert(err, check.IsNil)
	c.Assert(server.Start(), check.IsNil)
	defer func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	}()
	address := make(chan string, 1)
	go func() {
		for lines := bufio.NewScanner(stderr); lines.Scan(); {
			if _, a, ok := strings.Cut(lines.Text(), "SERVER ADDRESS: "); ok {
				address <- a
			}
		}
	}()
	var endpoint string
	select {
	case endpoint = <-address:
	case <-time.After(20 * time.Second):
		c.Fatal("the server didn't start")
	}
	pem, err := os.ReadFile(cert)
	c.Assert(err, check.IsNil)
	newJob := func(op Operation, k Kopia) (*Job, *bytes.Buffer) {
		k.Username, k.Hostname = "orders", "kanister"
		job, log := s.newKopiaJob(c, op, k)
		job.Config.Location = crv1alpha1.Location{Type: crv1alpha1.LocationTypeKopia, Endpoint: endpoint}
		writeJSON(c, job.CredentialsPath, Credentials{KopiaPassword: "user-password", KopiaCert: string(pem)})
		return job, log
	}
	job, log := newJob(OperationBackup, Kopia{Job: "two"})
	saved := serve(c, job, log, func(client *datasocket.Client) {
		c.Assert(upload(client, strings.NewReader("through the server")), check.IsNil)
	})
	c.Assert(saved.Succeeded(), check.Equals, true)
	c.Assert(run("snapshot", "list", "--all"), check.Matches, "(?s).*orders@kanister:/kopia/orders.*")
	job, log = newJob(OperationRestore, Kopia{Snapshot: saved.Snapshot})
	res := serve(c, job, log, func(client *datasocket.Client) {
		r, err := client.Download(context.Background())
		c.Assert(err, check.IsNil)
		got, err := io.ReadAll(r)
		c.Assert(err, check.IsNil)
		c.Assert(string(got), check.Equals, "through the server")
	})
	c.Assert(res.Succeeded(), check.Equals, true)
	job, log = newJob(OperationDelete, Kopia{Snapshot: saved.Snapshot})
	c.Assert(remove(c, job, log).Succeeded(), check.Equals, true, check.Commentf("%s", log))
	job, log = newJob(OperationDelete, Kopia{Snapshot: saved.Snapshot})
	writeJSON(c, job.CredentialsPath, Credentials{KopiaPassword: "wrong", KopiaCert: string(pem)})
	c.Assert(remove(c, job, log).Reason, check.Equals, ReasonRepositoryUnavailable)
}
